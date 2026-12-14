// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

const (
	cacheCredentialUntilAnnotation = "codespace.gitea.dev/cache-credentials-until"
	cacheLastCleanupAnnotation     = "codespace.gitea.dev/last-cleanup"
)

var errCacheCleanupNotDue = errors.New("cache cleanup is not due")

// Credential issuance and maintenance share one Lease so cleanup always
// observes the latest credential expiry, including after a Manager restart.
func cacheGCLeaseName(componentName string) string {
	return "cache-gc-" + componentName
}

func cacheCredentialDeadline(lease *coordinationv1.Lease) (time.Time, error) {
	value := lease.Annotations[cacheCredentialUntilAnnotation]
	if value == "" {
		return time.Time{}, nil
	}
	until, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("read cache credential expiry: %w", err)
	}
	return until, nil
}

func (s *ComponentServer) beginCacheGC(ctx context.Context, material *cacheMaterial, sessionID string, startIfIdle bool) (*componentv1.CacheGCGrant, error) {
	var owner coordinationv1.Lease
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.ManagementNamespace, Name: cacheOwnerLeaseName(material.component.Name)}, &owner); err != nil {
		return nil, err
	}
	if ptr.Deref(owner.Spec.HolderIdentity, "") != cacheOwnerHolder(string(material.component.UID), sessionID, material.config.Revision) || !cacheOwnerLeaseValid(&owner, material.component, material.config.Revision, time.Now()) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "cache owner lease is no longer current")
	}
	var grant *componentv1.CacheGCGrant
	err := s.updateCacheLease(ctx, material.component, cacheGCLeaseName(material.component.Name), func(lease *coordinationv1.Lease) error {
		until, err := cacheCredentialDeadline(lease)
		if err != nil {
			return err
		}
		now := metav1.NowMicro()
		deadline := cacheLeaseDeadline(lease)
		if !now.Time.Before(deadline) {
			if !startIfIdle {
				return errCacheCleanupNotDue
			}
			if value := lease.Annotations[cacheLastCleanupAnnotation]; value != "" {
				completedAt, err := time.Parse(time.RFC3339Nano, value)
				if err != nil {
					return fmt.Errorf("read cache cleanup time: %w", err)
				}
				if now.Time.Before(completedAt.Add(material.config.GCInterval.ToStdlib())) {
					return errCacheCleanupNotDue
				}
			}
			readyAt := now.Time
			if until.After(readyAt) {
				readyAt = until
			}
			duration := readyAt.Sub(now.Time) + cacheGCTTL
			lease.Spec = coordinationv1.LeaseSpec{
				HolderIdentity: ptr.To(sessionID + "/" + uuid.NewV4().String()),
				AcquireTime:    &now, RenewTime: &now,
				LeaseDurationSeconds: ptr.To(int32((duration + time.Second - 1) / time.Second)),
			}
		} else {
			// A replacement owner resumes the frozen cutoff, not a new drain.
			holder, _, _ := strings.Cut(ptr.Deref(lease.Spec.HolderIdentity, ""), "/")
			if holder != sessionID {
				lease.Spec.HolderIdentity = ptr.To(sessionID + "/" + uuid.NewV4().String())
			}
		}
		if lease.Spec.AcquireTime == nil {
			return fmt.Errorf("cache maintenance Lease has no acquisition time")
		}
		readyAt := lease.Spec.AcquireTime.Time
		if until.After(readyAt) {
			readyAt = until
		}
		_, grantID, _ := strings.Cut(ptr.Deref(lease.Spec.HolderIdentity, ""), "/")
		grant = &componentv1.CacheGCGrant{
			CacheId: material.component.Name, Id: grantID,
			ReadyAtUnixMilliseconds: readyAt.UnixMilli(), ExpiresAtUnixMilliseconds: cacheLeaseDeadline(lease).UnixMilli(),
		}
		return nil
	})
	if errors.Is(err, errCacheCleanupNotDue) {
		return nil, nil
	}
	return grant, err
}

func (s *ComponentServer) completeCacheGC(ctx context.Context, component *api.CodespaceComponent, sessionID, grantID string) error {
	return s.updateCacheLease(ctx, component, cacheGCLeaseName(component.Name), func(lease *coordinationv1.Lease) error {
		if ptr.Deref(lease.Spec.HolderIdentity, "") != sessionID+"/"+grantID {
			return connect.NewError(connect.CodeFailedPrecondition, "cache cleanup grant is no longer current")
		}
		lease.Spec = coordinationv1.LeaseSpec{}
		lease.Annotations[cacheLastCleanupAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
		return nil
	})
}
