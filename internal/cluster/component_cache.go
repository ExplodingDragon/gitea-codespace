// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	cachepkg "gitea.dev/codespace/internal/cache"
	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	componentpkg "gitea.dev/codespace/internal/component"
	configpkg "gitea.dev/codespace/internal/config"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"gitea.dev/codespace/internal/rpc/component/v1/componentv1connect"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	cacheCredentialTTL           = time.Hour
	cacheOwnerTTL                = 30 * time.Second
	cacheGCTTL                   = 10 * time.Minute
	cacheBytesAnnotation         = "codespace.gitea.dev/cache-bytes"
	cacheCleanupResultAnnotation = "codespace.gitea.dev/cleanup-result"
	cacheOwnerSequenceAnnotation = "codespace.gitea.dev/cache-owner-sequence"
)

func cacheOwnerLeaseName(componentName string) string {
	return "cache-owner-" + componentName
}

type cacheMaterial struct {
	component *api.CodespaceComponent
	config    configpkg.CacheConfig
	secret    *corev1.Secret
}

func (s *ComponentServer) runtimeCache(ctx context.Context, site *api.GiteaSite, cs *api.Codespace, create *codespacev1.CreateOperationPayload) (*agentv1.RuntimeCache, error) {
	if !site.Spec.Enabled || !site.DeletionTimestamp.IsZero() || site.UID != cs.Spec.Site.UID {
		return nil, fmt.Errorf("site identity is no longer current")
	}
	repositoryID, userID := create.GetRepository().GetRepositoryId(), create.GetGitIdentity().GetUserId()
	useBuildCache := cs.Spec.Runtime.DevContainer.BuildCache && repositoryID > 0 && userID > 0
	result := &agentv1.RuntimeCache{Credentials: make(map[string]*agentv1.RegistryCredential, 2)}
	expires := time.Now().Add(cacheCredentialTTL).Truncate(time.Second)
	for _, role := range []string{configpkg.RoleImageMirror, configpkg.RoleBuildCache} {
		if role == configpkg.RoleBuildCache && !useBuildCache {
			continue
		}
		material := s.selectCache(ctx, role, siteComponentReferences(&site.Spec, role), expires)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if material == nil {
			continue
		}
		namespace := ""
		if role == configpkg.RoleBuildCache {
			namespace = cachepkg.Namespace(material.secret.Data["registryKey"], string(site.UID), userID)
		}
		address := fmt.Sprintf("%s.%s.svc", material.component.Name, s.ManagementNamespace)
		token, err := cachepkg.SignCredential(material.secret.Data["tokenKey"], material.component.Name, namespace, expires)
		if err != nil {
			return nil, err
		}
		result.Credentials[address] = &agentv1.RegistryCredential{Username: cachepkg.Username, Password: token}
		if role == configpkg.RoleImageMirror {
			result.Mirrors = make(map[string]string, len(material.config.Upstreams))
			for upstream := range material.config.Upstreams {
				result.Mirrors[upstream] = "https://" + address + "/mirror/" + configpkg.CacheUpstreamID(upstream)
			}
		} else {
			result.BuildRegistry = "https://" + address + "/cache/" + namespace
			// BuildKit replaces a reference on export. Separate repository configurations
			// within the user's shared build namespace.
			result.BuildScope = fmt.Sprintf("%d/template", repositoryID)
			if source := create.DevContainer.GetRepositoryPath(); source != "" {
				result.BuildScope = fmt.Sprintf("%d/repository:%s", repositoryID, path.Clean(source))
			}
		}
		log.FromContext(ctx).Info("Selected runtime cache", "role", role, "cache", material.component.Name, "codespace", client.ObjectKeyFromObject(cs))
	}
	if len(result.Credentials) == 0 {
		return nil, nil
	}
	return result, nil
}

// Each role has its own preference order. Register the credential lifetime
// against the selected component's GC Lease before issuing any credentials.
func (s *ComponentServer) selectCache(ctx context.Context, role string, refs []api.ResourceReference, expires time.Time) *cacheMaterial {
	logger := log.FromContext(ctx).WithValues("role", role)
	for _, reference := range refs {
		if ctx.Err() != nil {
			break
		}
		var component api.CodespaceComponent
		err := s.Client.Get(ctx, types.NamespacedName{Name: reference.Name}, &component)
		if err != nil || component.UID != reference.UID || component.Spec.Role != role {
			logger.V(1).Info("Skip unavailable cache", "cache", reference.Name, "error", err)
			continue
		}
		available, err := s.cacheWriterReady(ctx, &component)
		if err != nil || !available {
			logger.V(1).Info("Skip cache without an active writer", "cache", reference.Name, "error", err)
			continue
		}
		material, err := s.cacheMaterial(ctx, &component)
		if err != nil {
			logger.Error(err, "Skip invalid cache configuration", "cache", reference.Name)
			continue
		}
		err = s.updateCacheLease(ctx, &component, cacheGCLeaseName(reference.Name), func(lease *coordinationv1.Lease) error {
			if time.Now().Before(cacheLeaseDeadline(lease)) {
				return connect.NewError(connect.CodeResourceExhausted, "cache maintenance is in progress")
			}
			until, err := cacheCredentialDeadline(lease)
			if err != nil {
				return err
			}
			if expires.After(until) {
				lease.Annotations[cacheCredentialUntilAnnotation] = expires.Format(time.RFC3339Nano)
			}
			return nil
		})
		if err == nil {
			return material
		}
		if connect.CodeOf(err) == connect.CodeResourceExhausted {
			logger.Info("Skip cache during maintenance", "cache", reference.Name)
		} else if ctx.Err() == nil {
			logger.Error(err, "Skip unavailable cache", "cache", reference.Name)
		}
	}
	return nil
}

func cacheWorkloadReady(component *api.CodespaceComponent) bool {
	available := meta.FindStatusCondition(component.Status.Conditions, "Available")
	return component.Spec.Cache != nil && component.Spec.Cache.Enabled && component.DeletionTimestamp.IsZero() &&
		component.Status.ObservedGeneration == component.Generation && available != nil &&
		available.ObservedGeneration == component.Generation && available.Status == metav1.ConditionTrue
}

func (s *ComponentServer) cacheWriterReady(ctx context.Context, component *api.CodespaceComponent) (bool, error) {
	if !cacheWorkloadReady(component) {
		return false, nil
	}
	var lease coordinationv1.Lease
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.ManagementNamespace, Name: cacheOwnerLeaseName(component.Name)}, &lease); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return cacheOwnerLeaseValid(&lease, component, max(component.Generation, 1), time.Now()), nil
}

func cacheOwnerLeaseValid(lease *coordinationv1.Lease, component *api.CodespaceComponent, revision int64, now time.Time) bool {
	if lease.Labels[ComponentUIDLabel] != string(component.UID) || !metav1.IsControlledBy(lease, component) || !lease.DeletionTimestamp.IsZero() || !now.Before(cacheLeaseDeadline(lease)) {
		return false
	}
	holder := strings.Split(ptr.Deref(lease.Spec.HolderIdentity, ""), "/")
	return len(holder) == 3 && holder[0] == string(component.UID) && holder[1] != "" && holder[2] == strconv.FormatInt(revision, 10)
}

func (s *ComponentServer) cacheForIdentity(ctx context.Context, identity componentIdentity) (*cacheMaterial, error) {
	component, err := s.currentComponent(ctx, identity)
	if err != nil {
		return nil, err
	}
	return s.cacheMaterial(ctx, component)
}

func (s *ComponentServer) cacheMaterial(ctx context.Context, component *api.CodespaceComponent) (*cacheMaterial, error) {
	config, err := component.CacheConfig()
	if err != nil {
		return nil, err
	}
	secretName := component.Name + "-cache"
	var secret corev1.Secret
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.ManagementNamespace, Name: secretName}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, connect.NewError(connect.CodePermissionDenied, "cache credentials were removed")
		}
		return nil, fmt.Errorf("load cache Secret: %w", err)
	}
	if secret.Labels[ComponentUIDLabel] != string(component.UID) || !metav1.IsControlledBy(&secret, component) || !secret.DeletionTimestamp.IsZero() {
		return nil, connect.NewError(connect.CodePermissionDenied, "cache Secret identity is invalid")
	}
	if len(secret.Data["registryKey"]) < 32 || len(secret.Data["tokenKey"]) < 32 {
		return nil, fmt.Errorf("cache signing material is invalid")
	}
	return &cacheMaterial{component: component, config: config, secret: &secret}, nil
}

func cacheLeaseDeadline(lease *coordinationv1.Lease) time.Time {
	if ptr.Deref(lease.Spec.HolderIdentity, "") == "" || lease.Spec.RenewTime == nil {
		return time.Time{}
	}
	return lease.Spec.RenewTime.Add(time.Duration(ptr.Deref(lease.Spec.LeaseDurationSeconds, 0)) * time.Second)
}

// The writer and maintenance Leases have independent lifetimes, but both
// require the same component ownership checks and resourceVersion retry.
func (s *ComponentServer) updateCacheLease(ctx context.Context, component *api.CodespaceComponent, name string, update func(*coordinationv1.Lease) error) error {
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.ManagementNamespace}}
		err := s.Client.Get(ctx, client.ObjectKeyFromObject(lease), lease)
		missing := apierrors.IsNotFound(err)
		if err != nil && !missing {
			return err
		}
		if missing {
			lease.Labels = map[string]string{ComponentUIDLabel: string(component.UID)}
			lease.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(component, api.GroupVersion.WithKind("CodespaceComponent"))}
		} else if lease.Labels[ComponentUIDLabel] != string(component.UID) || !metav1.IsControlledBy(lease, component) || !lease.DeletionTimestamp.IsZero() {
			return connect.NewError(connect.CodeFailedPrecondition, "cache Lease ownership changed")
		}
		if lease.Annotations == nil {
			lease.Annotations = make(map[string]string)
		}
		if err := update(lease); err != nil {
			return err
		}
		if missing {
			return s.Client.Create(ctx, lease)
		}
		return s.Client.Update(ctx, lease)
	})
}

func cacheOwnerHolder(uid, sessionID string, revision int64) string {
	return strings.Join([]string{uid, sessionID, strconv.FormatInt(revision, 10)}, "/")
}

// A reconnect advances the same writer's sequence. A delayed request from
// the old stream must not renew a replaced writer, even after a leader change.
func (s *ComponentServer) updateCacheOwner(ctx context.Context, material *cacheMaterial, request *componentv1.CacheControlRequest, claim bool) error {
	if !material.config.Enabled {
		return connect.NewError(connect.CodeFailedPrecondition, "cache is disabled")
	}
	uid := string(material.component.UID)
	holder := cacheOwnerHolder(uid, request.SessionId, material.config.Revision)
	return s.updateCacheLease(ctx, material.component, cacheOwnerLeaseName(material.component.Name), func(lease *coordinationv1.Lease) error {
		now := metav1.NowMicro()
		current := ptr.Deref(lease.Spec.HolderIdentity, "")
		sameWriter := strings.HasPrefix(current, uid+"/"+request.SessionId+"/")
		if !now.Time.Before(cacheLeaseDeadline(lease)) {
			if !claim || sameWriter {
				return connect.NewError(connect.CodeFailedPrecondition, "cache writer lease expired")
			}
			lease.Spec.AcquireTime = &now
			lease.Spec.HolderIdentity = ptr.To(holder)
		} else {
			if claim && !sameWriter {
				return connect.NewError(connect.CodeResourceExhausted, "cache storage already has an active writer")
			}
			sequence, _ := strconv.ParseUint(lease.Annotations[cacheOwnerSequenceAnnotation], 10, 64)
			if current != holder || request.Sequence <= sequence {
				return connect.NewError(connect.CodeFailedPrecondition, "cache writer, configuration or stream is no longer current")
			}
		}
		lease.Spec.LeaseDurationSeconds = ptr.To(int32(cacheOwnerTTL / time.Second))
		lease.Spec.RenewTime = &now
		lease.Annotations[cacheOwnerSequenceAnnotation] = strconv.FormatUint(request.Sequence, 10)
		if status := request.Status; status != nil {
			lease.Annotations[cacheBytesAnnotation] = strconv.FormatInt(status.CacheBytes, 10)
			lease.Annotations[cacheCleanupResultAnnotation] = status.CleanupResult
		}
		return nil
	})
}

func (s *ComponentServer) CacheControl(ctx context.Context, stream componentv1connect.ComponentServiceCacheControlServerStream) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	if first.SessionId == "" || strings.Contains(first.SessionId, "/") || first.Sequence == 0 {
		return connect.NewError(connect.CodeInvalidArgument, "cache control identity is invalid")
	}
	identity, err := componentIdentityFromContext(ctx, configpkg.RoleImageMirror, configpkg.RoleBuildCache)
	if err != nil {
		return err
	}
	changes, unsubscribe := s.Changes.Subscribe(types.UID(identity.UID))
	defer unsubscribe()
	material, err := s.cacheForIdentity(ctx, identity)
	if err != nil {
		return err
	}
	if err := s.updateCacheOwner(ctx, material, first, true); err != nil {
		return err
	}
	// Keep the Lease until expiry: disconnect does not prove the old cache stopped writing.

	requests, receiveErrors := receiveControlRequests(ctx, stream.Receive)
	sequence, lastRevision := first.Sequence, material.config.Revision
	if err := stream.Send(&componentv1.CacheControlResponse{
		Sequence: sequence, PermitValidForMilliseconds: cacheOwnerTTL.Milliseconds(), Config: componentpkg.CacheConfigToProto(material.config),
	}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return connect.NewError(connect.CodeCanceled, ctx.Err().Error()).WithCause(ctx.Err())
		case err := <-receiveErrors:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case request := <-requests:
			if request.SessionId != first.SessionId || request.Sequence <= sequence {
				return connect.NewError(connect.CodeInvalidArgument, "cache control sequence is invalid")
			}
			sequence = request.Sequence
			material, err = s.cacheForIdentity(ctx, identity)
			if err != nil {
				return err
			}
			if err := s.updateCacheOwner(ctx, material, request, false); err != nil {
				return err
			}
			response := &componentv1.CacheControlResponse{Sequence: sequence, PermitValidForMilliseconds: cacheOwnerTTL.Milliseconds()}
			switch maintenance := request.Maintenance.(type) {
			case *componentv1.CacheControlRequest_BeginGc:
				response.GcGrant, err = s.beginCacheGC(ctx, material, first.SessionId, maintenance.BeginGc.GetStartIfIdle())
			case *componentv1.CacheControlRequest_CompleteGc:
				err = s.completeCacheGC(ctx, material.component, first.SessionId, maintenance.CompleteGc.GrantId)
			}
			if err != nil {
				return err
			}
			if err := stream.Send(response); err != nil {
				return err
			}
		case <-changes:
			current, err := s.cacheForIdentity(ctx, identity)
			if err != nil {
				return err
			}
			if current.config.Revision != lastRevision {
				if err := stream.Send(&componentv1.CacheControlResponse{Sequence: sequence, Config: componentpkg.CacheConfigToProto(current.config)}); err != nil {
					return err
				}
				lastRevision = current.config.Revision
			}
		}
	}
}
