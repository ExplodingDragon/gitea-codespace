// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"testing"

	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func managedCacheVolume(component *api.CodespaceComponent, storageClass string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:            component.Name,
			Namespace:       "codespace-system",
			UID:             "cache-volume-uid",
			Labels:          map[string]string{ComponentUIDLabel: string(component.UID)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(component, api.GroupVersion.WithKind("CodespaceComponent"))},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To(storageClass),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")},
			},
		},
	}
}

func TestAdminSaveComponentWithExistingCacheVolume(t *testing.T) {
	ctx := t.Context()
	component := testBuildCacheComponent("cache", "cache-uid")
	component.Spec.Cache.Storage.VolumeSize = "2Gi"
	claim := managedCacheVolume(component, "fast")
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(component, claim).Build()
	server := &AdminServer{Client: c, Namespace: claim.Namespace}

	// The assigned default class can outlive its StorageClass object.
	updated := component.DeepCopy().Spec
	updated.DisplayName = "Updated cache"
	require.NoError(t, server.saveComponent(ctx, component, adminComponentWrite{Spec: updated}, false))
	status, err := server.componentStatus(ctx, component)
	require.NoError(t, err)
	require.True(t, status.StorageClassLocked)
	require.Equal(t, "fast", status.StorageClassName)

	changed := component.DeepCopy().Spec
	changed.Cache.Storage.StorageClassName = "slow"
	require.ErrorContains(t, server.saveComponent(ctx, component.DeepCopy(), adminComponentWrite{Spec: changed}, false), "storage class cannot be changed")
	changed = component.DeepCopy().Spec
	changed.Cache.Storage.VolumeSize = "1Gi"
	require.ErrorContains(t, server.saveComponent(ctx, component.DeepCopy(), adminComponentWrite{Spec: changed}, false), "cannot shrink")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(claim), claim))
	claim.Labels[ComponentUIDLabel] = "other-component-uid"
	require.NoError(t, c.Update(ctx, claim))
	err = server.saveComponent(ctx, component, adminComponentWrite{Spec: updated}, false)
	require.True(t, apierrors.IsConflict(err), err)
	var stored api.CodespaceComponent
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(component), &stored))
	require.Equal(t, updated.Cache.Storage, stored.Spec.Cache.Storage)
}
