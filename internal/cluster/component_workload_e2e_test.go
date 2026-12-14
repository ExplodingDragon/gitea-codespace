// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"testing"
	"time"
	"uuid"

	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestKubernetesE2EComponentWorkloads(t *testing.T) {
	cluster := newE2ECluster(t, 6*time.Minute)
	namespace := cluster.managementNamespace
	server := &AdminServer{Client: cluster.Client, Namespace: namespace}
	suffix := uuid.NewV4().String()[:8]

	gateway := &api.CodespaceComponent{ObjectMeta: metav1.ObjectMeta{Name: "gateway-" + suffix, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	gatewaySpec := testGatewayComponent(gateway.Name, "").Spec
	gatewaySpec.DisplayName = "E2E gateway"
	gatewaySpec.Gateway.EndpointBaseURL = "https://gateway-" + suffix + ".example.test"
	gatewaySpec.Gateway.SSHExternalAddress = "gateway-" + suffix + ".example.test:22"
	imageMirror := &api.CodespaceComponent{ObjectMeta: metav1.ObjectMeta{Name: "mirror-" + suffix, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	imageMirrorSpec := testImageMirrorComponent(imageMirror.Name, "").Spec
	imageMirrorSpec.DisplayName, imageMirrorSpec.Cache.MaxSize = "E2E image mirror", "512MiB"
	buildCache := &api.CodespaceComponent{ObjectMeta: metav1.ObjectMeta{Name: "build-" + suffix, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	buildCacheSpec := testBuildCacheComponent(buildCache.Name, "").Spec
	buildCacheSpec.DisplayName, buildCacheSpec.Cache.MaxSize = "E2E build cache", "512MiB"
	components := []*api.CodespaceComponent{gateway, imageMirror, buildCache}
	caches := components[1:]
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		for _, component := range components {
			var current api.CodespaceComponent
			if err := cluster.Get(cleanup, types.NamespacedName{Name: component.Name}, &current); err == nil {
				if err := client.IgnoreNotFound(cluster.Delete(cleanup, &current, client.Preconditions{UID: &current.UID})); err != nil {
					t.Errorf("delete E2E component %s: %v", component.Name, err)
				}
			} else if !apierrors.IsNotFound(err) {
				t.Errorf("read E2E component %s for cleanup: %v", component.Name, err)
			}
		}
		for _, cache := range caches {
			assert.Eventually(t, func() bool {
				return apierrors.IsNotFound(cluster.Get(cleanup, types.NamespacedName{Namespace: namespace, Name: cacheOwnerLeaseName(cache.Name)}, &coordinationv1.Lease{}))
			}, cacheOwnerTTL+15*time.Second, time.Second)
		}
		for _, component := range components {
			assert.Eventually(t, func() bool {
				return apierrors.IsNotFound(cluster.Get(cleanup, types.NamespacedName{Namespace: namespace, Name: component.Name + "-identity"}, &corev1.Secret{}))
			}, 30*time.Second, time.Second)
			assert.Eventually(t, func() bool {
				return apierrors.IsNotFound(cluster.Get(cleanup, client.ObjectKeyFromObject(component), &api.CodespaceComponent{}))
			}, 30*time.Second, time.Second)
		}
	})
	require.NoError(t, server.saveComponent(cluster.ctx, gateway, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: gateway.Name}, Spec: gatewaySpec}, true))
	require.NoError(t, server.saveComponent(cluster.ctx, imageMirror, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: imageMirror.Name}, Spec: imageMirrorSpec}, true))
	require.NoError(t, server.saveComponent(cluster.ctx, buildCache, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: buildCache.Name}, Spec: buildCacheSpec}, true))

	for _, component := range components {
		desired := int32(1)
		if component.Spec.Gateway != nil {
			desired = component.Spec.Gateway.Replicas
		}
		require.Eventually(t, func() bool {
			var deployment appsv1.Deployment
			if cluster.Get(cluster.ctx, types.NamespacedName{Namespace: namespace, Name: component.Name}, &deployment) != nil {
				return false
			}
			return deployment.Status.ReadyReplicas == desired && deployment.Status.AvailableReplicas == desired
		}, 2*time.Minute, time.Second)
		var service corev1.Service
		require.NoError(t, cluster.Get(cluster.ctx, types.NamespacedName{Namespace: namespace, Name: component.Name}, &service))
		require.Equal(t, string(component.UID), service.Spec.Selector[ComponentUIDLabel])
		var identity corev1.Secret
		require.NoError(t, cluster.Get(cluster.ctx, types.NamespacedName{Namespace: namespace, Name: component.Name + "-identity"}, &identity))
		require.True(t, metav1.IsControlledBy(&identity, component))
	}

	// The Deployment, component status and writer Lease reconcile independently.
	require.Eventually(t, func() bool {
		items, err := server.listResources(cluster.ctx, "components")
		if err != nil {
			return false
		}
		var available int
		for _, item := range items {
			if (item.Name == gateway.Name || item.Name == imageMirror.Name || item.Name == buildCache.Name) && item.Status.(adminComponentStatus).Available {
				available++
			}
		}
		return available == 3
	}, time.Minute, time.Second, "all components must be available before leader failover")

	// Disabling a component retains its last usage report. Its writer permit
	// expires normally, while the other component keeps serving requests.
	var current api.CodespaceComponent
	require.NoError(t, cluster.Get(cluster.ctx, client.ObjectKeyFromObject(buildCache), &current))
	current.Spec.Cache.Enabled = false
	require.NoError(t, cluster.Update(cluster.ctx, &current))
	buildKey := types.NamespacedName{Namespace: namespace, Name: buildCache.Name}
	leaseKey := types.NamespacedName{Namespace: namespace, Name: cacheOwnerLeaseName(buildCache.Name)}
	require.Eventually(t, func() bool {
		var deployment appsv1.Deployment
		var lease coordinationv1.Lease
		return cluster.Get(cluster.ctx, buildKey, &deployment) == nil && ptr.Deref(deployment.Spec.Replicas, -1) == 0 && deployment.Status.Replicas == 0 &&
			cluster.Get(cluster.ctx, leaseKey, &lease) == nil && !time.Now().Before(cacheLeaseDeadline(&lease))
	}, time.Minute, time.Second, "build cache did not stop")
	var mirrorLease coordinationv1.Lease
	require.NoError(t, cluster.Get(cluster.ctx, types.NamespacedName{Namespace: namespace, Name: cacheOwnerLeaseName(imageMirror.Name)}, &mirrorLease))
	require.True(t, cacheOwnerLeaseValid(&mirrorLease, imageMirror, imageMirror.Generation, time.Now()))
	require.NoError(t, cluster.Get(cluster.ctx, client.ObjectKeyFromObject(buildCache), &current))
	current.Spec.Cache.Enabled = true
	require.NoError(t, cluster.Update(cluster.ctx, &current))
	var buildLease coordinationv1.Lease
	require.Eventually(t, func() bool {
		var deployment appsv1.Deployment
		return cluster.Get(cluster.ctx, buildKey, &deployment) == nil && deployment.Status.ReadyReplicas == 1 &&
			cluster.Get(cluster.ctx, leaseKey, &buildLease) == nil && cacheOwnerLeaseValid(&buildLease, &current, current.Generation, time.Now())
	}, 2*time.Minute, time.Second, "build cache did not resume")
	verifyManagerFailover(t, cluster)
	switched := time.Now()
	for _, lease := range []*coordinationv1.Lease{&mirrorLease, &buildLease} {
		require.Eventually(t, func() bool {
			var renewed coordinationv1.Lease
			return cluster.Get(cluster.ctx, client.ObjectKeyFromObject(lease), &renewed) == nil &&
				ptr.Deref(renewed.Spec.HolderIdentity, "") == *lease.Spec.HolderIdentity &&
				renewed.Spec.RenewTime != nil && renewed.Spec.RenewTime.Time.After(switched)
		}, 20*time.Second, time.Second, "%s must renew with the new Manager", lease.Name)
	}
}
