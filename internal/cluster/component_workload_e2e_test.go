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
	cache := &api.CodespaceComponent{ObjectMeta: metav1.ObjectMeta{Name: "cache-" + suffix, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	cacheSpec := testCacheComponent(cache.Name, "").Spec
	cacheSpec.DisplayName, cacheSpec.Cache.MaxSize = "E2E cache", "512MiB"
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		for _, component := range []*api.CodespaceComponent{gateway, cache} {
			var current api.CodespaceComponent
			if err := cluster.Get(cleanup, types.NamespacedName{Name: component.Name}, &current); err == nil {
				if err := client.IgnoreNotFound(cluster.Delete(cleanup, &current, client.Preconditions{UID: &current.UID})); err != nil {
					t.Errorf("delete E2E component %s: %v", component.Name, err)
				}
			} else if !apierrors.IsNotFound(err) {
				t.Errorf("read E2E component %s for cleanup: %v", component.Name, err)
			}
		}
		assert.Eventually(t, func() bool {
			return apierrors.IsNotFound(cluster.Get(cleanup, types.NamespacedName{Namespace: namespace, Name: cacheOwnerLeaseName(cache.Name)}, &coordinationv1.Lease{}))
		}, cacheOwnerTTL+15*time.Second, time.Second)
		for _, component := range []*api.CodespaceComponent{gateway, cache} {
			assert.Eventually(t, func() bool {
				return apierrors.IsNotFound(cluster.Get(cleanup, types.NamespacedName{Namespace: namespace, Name: component.Name + "-identity"}, &corev1.Secret{}))
			}, 30*time.Second, time.Second)
			assert.Eventually(t, func() bool {
				return apierrors.IsNotFound(cluster.Get(cleanup, client.ObjectKeyFromObject(component), &api.CodespaceComponent{}))
			}, 30*time.Second, time.Second)
		}
	})
	require.NoError(t, server.saveComponent(cluster.ctx, gateway, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: gateway.Name}, Spec: gatewaySpec}, true))
	require.NoError(t, server.saveComponent(cluster.ctx, cache, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: cache.Name}, Spec: cacheSpec}, true))

	for _, component := range []*api.CodespaceComponent{gateway, cache} {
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
			if (item.Name == gateway.Name || item.Name == cache.Name) && item.Status.(adminComponentStatus).Available {
				available++
			}
		}
		return available == 2
	}, time.Minute, time.Second, "both components must be available before leader failover")

	var lease coordinationv1.Lease
	require.NoError(t, cluster.Get(cluster.ctx, types.NamespacedName{Namespace: namespace, Name: cacheOwnerLeaseName(cache.Name)}, &lease))
	require.NotNil(t, lease.Spec.HolderIdentity)
	holder := *lease.Spec.HolderIdentity
	verifyManagerFailover(t, cluster)
	switched := time.Now()
	require.Eventually(t, func() bool {
		var current coordinationv1.Lease
		return cluster.Get(cluster.ctx, client.ObjectKeyFromObject(&lease), &current) == nil &&
			current.Spec.HolderIdentity != nil && *current.Spec.HolderIdentity == holder &&
			current.Spec.RenewTime != nil && current.Spec.RenewTime.Time.After(switched)
	}, 20*time.Second, time.Second, "the existing Registry must renew with the new Manager")
}
