// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	configpkg "gitea.dev/codespace/internal/config"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCacheWriterLeaseLifecycle(t *testing.T) {
	ctx := t.Context()
	component := testBuildCacheComponent("cache", "cache-uid")
	client := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(component).Build()
	server := &ComponentServer{Client: client, ManagementNamespace: "codespace-system"}
	material := &cacheMaterial{component: component, config: configpkg.CacheConfig{Enabled: true, Revision: component.Generation}}

	require.NoError(t, server.updateCacheOwner(ctx, material, &componentv1.CacheControlRequest{SessionId: "registry", Sequence: 10}, true))
	require.NoError(t, server.updateCacheOwner(ctx, material, &componentv1.CacheControlRequest{SessionId: "registry", Sequence: 11}, true))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(server.updateCacheOwner(ctx, material, &componentv1.CacheControlRequest{SessionId: "registry", Sequence: 10}, false)))
	require.NoError(t, server.updateCacheOwner(ctx, material, &componentv1.CacheControlRequest{SessionId: "registry", Sequence: 12, Status: &componentv1.CacheStatus{CacheBytes: 1}}, false))

	var lease coordinationv1.Lease
	key := types.NamespacedName{Namespace: "codespace-system", Name: cacheOwnerLeaseName(component.Name)}
	require.NoError(t, client.Get(ctx, key, &lease))
	require.Equal(t, "12", lease.Annotations[cacheOwnerSequenceAnnotation])
	require.Equal(t, int32(cacheOwnerTTL/time.Second), ptr.Deref(lease.Spec.LeaseDurationSeconds, 0))

	component.Status = api.CodespaceComponentStatus{}
	available, err := server.cacheWriterReady(ctx, component)
	require.NoError(t, err)
	require.False(t, available)

	component.Status = api.CodespaceComponentStatus{
		ObservedGeneration: component.Generation,
		Conditions:         []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue, ObservedGeneration: component.Generation}},
	}
	available, err = server.cacheWriterReady(ctx, component)
	require.NoError(t, err)
	require.True(t, available)

	material.config.Revision++
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(server.updateCacheOwner(ctx, material, &componentv1.CacheControlRequest{SessionId: "registry", Sequence: 13}, true)))

	require.NoError(t, client.Get(ctx, key, &lease))
	require.Equal(t, cacheOwnerHolder(string(component.UID), "registry", component.Generation), ptr.Deref(lease.Spec.HolderIdentity, ""))
	lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now().Add(-cacheOwnerTTL - time.Second)))
	require.NoError(t, client.Update(ctx, &lease))
	material.config.Revision = component.Generation
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(server.updateCacheOwner(ctx, material, &componentv1.CacheControlRequest{SessionId: "registry", Sequence: 13}, true)))
	require.NoError(t, server.updateCacheOwner(ctx, material, &componentv1.CacheControlRequest{SessionId: "replacement", Sequence: 1}, true))
}
