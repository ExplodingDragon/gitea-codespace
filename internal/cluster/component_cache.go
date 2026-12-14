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
	cacheMirrorBytesAnnotation   = "codespace.gitea.dev/mirror-bytes"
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

func (s *ComponentServer) runtimeCache(ctx context.Context, cs *api.Codespace, operation *codespacev1.OperationPayload) (*agentv1.RuntimeCache, error) {
	create := operation.GetCreate()
	if create == nil || create.Repository == nil || create.GitIdentity == nil {
		return nil, nil
	}
	var site api.GiteaSite
	if err := s.Client.Get(ctx, types.NamespacedName{Name: cs.Spec.Site.Name}, &site); err != nil {
		return nil, err
	}
	if site.UID != cs.Spec.Site.UID || !site.Spec.Enabled {
		return nil, fmt.Errorf("site identity is no longer current")
	}
	for _, reference := range site.Spec.Caches {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		material, err := s.cacheByReference(ctx, reference)
		if err != nil || !material.config.Enabled {
			log.FromContext(ctx).V(1).Info("Skip unavailable cache configuration", "cache", reference.Name, "error", err)
			continue
		}
		policy := configpkg.CachePolicy{Public: len(material.config.Upstreams) > 0, Build: cs.Spec.Runtime.DevContainer.BuildCache}
		if !policy.Public && !policy.Build {
			continue
		}
		available, err := s.cacheAvailable(ctx, material)
		if err != nil || !available {
			log.FromContext(ctx).V(1).Info("Skip cache without an active service", "cache", reference.Name, "error", err)
			continue
		}
		namespace := cachepkg.Namespace(material.secret.Data["registryKey"], string(site.UID), create.GitIdentity.UserId)
		expires := time.Now().Add(cacheCredentialTTL).Truncate(time.Second)
		token, err := cachepkg.SignCredential(material.secret.Data["tokenKey"], material.component.Name, namespace, policy, expires)
		if err != nil {
			return nil, err
		}
		// Register the entire credential lifetime before the client can use it.
		// GC and issuance update the same Lease, including on Manager restart.
		err = s.updateCacheLease(ctx, material.component, cacheGCLeaseName(material.component.Name), func(lease *coordinationv1.Lease) error {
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
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if connect.CodeOf(err) != connect.CodeResourceExhausted {
				log.FromContext(ctx).Error(err, "Skip unavailable build cache", "cache", material.component.Name, "codespace", client.ObjectKeyFromObject(cs))
			} else {
				log.FromContext(ctx).Info("Skip cache during maintenance", "cache", material.component.Name)
			}
			continue
		}
		registryAddress := fmt.Sprintf("%s.%s.svc", material.component.Name, s.ManagementNamespace)
		registryURL := "https://" + registryAddress
		result := &agentv1.RuntimeCache{
			Mirrors:     make(map[string]string, len(material.config.Upstreams)),
			Credentials: make(map[string]*agentv1.RegistryCredential, 1),
		}
		for upstream := range material.config.Upstreams {
			result.Mirrors[upstream] = registryURL + "/mirror/" + configpkg.CacheUpstreamID(upstream)
		}
		result.Credentials[registryAddress] = &agentv1.RegistryCredential{Username: cachepkg.Username, Password: token}
		if policy.Build {
			result.BuildRegistry = registryURL + "/cache/" + namespace
			// BuildKit exports replace one reference; keep each repository's
			// configuration separate inside the shared personal namespace.
			result.BuildScope = fmt.Sprintf("%d/template", create.Repository.RepositoryId)
			if source := create.DevContainer.GetRepositoryPath(); source != "" {
				result.BuildScope = fmt.Sprintf("%d/repository:%s", create.Repository.RepositoryId, path.Clean(source))
			}
		}
		log.FromContext(ctx).Info("Selected runtime cache", "cache", material.component.Name, "codespace", client.ObjectKeyFromObject(cs))
		return result, nil
	}
	log.FromContext(ctx).Info("Creating runtime without a cache", "configured_caches", len(site.Spec.Caches), "codespace", client.ObjectKeyFromObject(cs))
	return nil, ctx.Err()
}

func cacheWorkloadReady(component *api.CodespaceComponent) bool {
	available := meta.FindStatusCondition(component.Status.Conditions, "Available")
	return component.Spec.Cache != nil && component.Spec.Cache.Enabled && component.DeletionTimestamp.IsZero() &&
		component.Status.ObservedGeneration == component.Generation && available != nil &&
		available.ObservedGeneration == component.Generation && available.Status == metav1.ConditionTrue
}

func (s *ComponentServer) cacheAvailable(ctx context.Context, material *cacheMaterial) (bool, error) {
	if !cacheWorkloadReady(material.component) {
		return false, nil
	}
	var lease coordinationv1.Lease
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.ManagementNamespace, Name: cacheOwnerLeaseName(material.component.Name)}, &lease); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return cacheOwnerLeaseValid(&lease, material.component, material.config.Revision, time.Now()), nil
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

func (s *ComponentServer) cacheByReference(ctx context.Context, reference api.ResourceReference) (*cacheMaterial, error) {
	var component api.CodespaceComponent
	if err := s.Client.Get(ctx, types.NamespacedName{Name: reference.Name}, &component); err != nil {
		return nil, err
	}
	if component.UID != reference.UID || component.Spec.Role != "cache" || !component.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("cache reference is no longer current")
	}
	return s.cacheMaterial(ctx, &component)
}

func (s *ComponentServer) cacheMaterial(ctx context.Context, component *api.CodespaceComponent) (*cacheMaterial, error) {
	config, err := cacheComponentConfig(component)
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
	if config.Storage.Driver == "s3" {
		config.Storage.S3.AccessKey = string(secret.Data["s3AccessKey"])
		config.Storage.S3.SecretKey = string(secret.Data["s3SecretKey"])
	}
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("cache configuration is invalid: %w", err)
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
			lease.Annotations[cacheMirrorBytesAnnotation] = strconv.FormatInt(status.MirrorBytes, 10)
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
	identity, err := componentIdentityFromContext(ctx, "cache")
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
