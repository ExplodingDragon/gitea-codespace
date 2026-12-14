// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	configpkg "gitea.dev/codespace/internal/config"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
)

type adminComponentWrite struct {
	adminWriteIdentity
	Spec        api.CodespaceComponentSpec `json:"spec"`
	S3AccessKey string                     `json:"s3AccessKey,omitempty"`
	S3SecretKey string                     `json:"s3SecretKey,omitempty"`
}

type adminComponentStatus struct {
	Available                bool              `json:"available"`
	ReadyReplicas            int32             `json:"readyReplicas"`
	DesiredReplicas          int32             `json:"desiredReplicas"`
	HTTPExposureConfigured   bool              `json:"httpExposureConfigured,omitempty"`
	SSHExposureConfigured    bool              `json:"sshExposureConfigured,omitempty"`
	ServiceNamespace         string            `json:"serviceNamespace,omitempty"`
	ServiceName              string            `json:"serviceName,omitempty"`
	SSHLoadBalancerAddresses []string          `json:"sshLoadBalancerAddresses,omitempty"`
	LastHeartbeat            *metav1.MicroTime `json:"lastHeartbeat,omitempty"`
	CacheBytes               int64             `json:"cacheBytes,omitempty"`
	Maintenance              bool              `json:"maintenance,omitempty"`
	CleanupResult            string            `json:"cleanupResult,omitempty"`
	StorageClassName         string            `json:"storageClassName,omitempty"`
	StorageClassLocked       bool              `json:"storageClassLocked,omitempty"`
}

func (s *AdminServer) rotateGatewayHostKey(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost || len(validation.IsDNS1123Subdomain(name)) != 0 {
		http.NotFound(w, r)
		return
	}
	var body adminWriteIdentity
	if !decodeAdminJSON(w, r, &body) {
		return
	}
	var component api.CodespaceComponent
	if err := s.Client.Get(r.Context(), types.NamespacedName{Name: name}, &component); err != nil {
		writeAdminError(w, r, err)
		return
	}
	if body.Name != name || body.UID == "" || body.ResourceVersion == "" || component.UID != body.UID || component.ResourceVersion != body.ResourceVersion || !component.DeletionTimestamp.IsZero() {
		writeAdminProblem(w, r, http.StatusConflict, "resource_conflict", "component changed; reload before rotating its SSH host key")
		return
	}
	if component.Spec.Role != configpkg.RoleGateway {
		writeAdminProblem(w, r, http.StatusBadRequest, "invalid_configuration", "only Gateway components have an SSH host key")
		return
	}
	var secret corev1.Secret
	if err := s.Client.Get(r.Context(), types.NamespacedName{Namespace: s.Namespace, Name: gatewayHostKeySecretName(component.Name)}, &secret); err != nil {
		writeAdminError(w, r, err)
		return
	}
	if secret.Labels[ComponentUIDLabel] != string(component.UID) || !metav1.IsControlledBy(&secret, &component) || !secret.DeletionTimestamp.IsZero() {
		writeAdminProblem(w, r, http.StatusConflict, "resource_conflict", "Gateway SSH host key ownership changed")
		return
	}
	hostKey, err := generateGatewayHostKey()
	if err != nil {
		writeAdminError(w, r, err)
		return
	}
	if secret.Data == nil {
		secret.Data = make(map[string][]byte)
	}
	secret.Data["hostKey"] = hostKey
	if err := s.Client.Update(r.Context(), &secret); err != nil {
		writeAdminError(w, r, err)
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]string{"name": name})
}

func (s *AdminServer) componentStatus(ctx context.Context, component *api.CodespaceComponent) (adminComponentStatus, error) {
	status := adminComponentStatus{DesiredReplicas: componentReplicas(&component.Spec)}
	key := types.NamespacedName{Namespace: s.Namespace, Name: component.Name}
	var deployment appsv1.Deployment
	err := s.Client.Get(ctx, key, &deployment)
	if err != nil && !apierrors.IsNotFound(err) {
		return status, err
	}
	if err == nil && metav1.IsControlledBy(&deployment, component) {
		status.ReadyReplicas = deployment.Status.ReadyReplicas
	}
	var service corev1.Service
	if err := s.Client.Get(ctx, key, &service); err != nil && !apierrors.IsNotFound(err) {
		return status, err
	} else if err == nil && metav1.IsControlledBy(&service, component) {
		status.ServiceNamespace, status.ServiceName = service.Namespace, service.Name
	}
	if !configpkg.IsCacheRole(component.Spec.Role) {
		status.Available = status.ReadyReplicas > 0
		status.HTTPExposureConfigured = meta.IsStatusConditionTrue(component.Status.Conditions, "HTTPExposureConfigured")
		status.SSHExposureConfigured = meta.IsStatusConditionTrue(component.Status.Conditions, "SSHExposureConfigured")
		var loadBalancer corev1.Service
		if err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: component.Name + "-ssh"}, &loadBalancer); err != nil && !apierrors.IsNotFound(err) {
			return status, err
		} else if err == nil && metav1.IsControlledBy(&loadBalancer, component) {
			for _, ingress := range loadBalancer.Status.LoadBalancer.Ingress {
				if ingress.IP != "" {
					status.SSHLoadBalancerAddresses = append(status.SSHLoadBalancerAddresses, ingress.IP)
				} else if ingress.Hostname != "" {
					status.SSHLoadBalancerAddresses = append(status.SSHLoadBalancerAddresses, ingress.Hostname)
				}
			}
			sort.Strings(status.SSHLoadBalancerAddresses)
		}
		return status, nil
	}
	if component.Spec.Cache != nil && component.Spec.Cache.Storage.Driver == "filesystem" {
		var claim corev1.PersistentVolumeClaim
		if err := s.Client.Get(ctx, key, &claim); err == nil {
			if metav1.IsControlledBy(&claim, component) && claim.Labels[ComponentUIDLabel] == string(component.UID) {
				status.StorageClassName = ptr.Deref(claim.Spec.StorageClassName, "")
				status.StorageClassLocked = true
			}
		} else if !apierrors.IsNotFound(err) {
			return status, err
		}
	}
	var lease coordinationv1.Lease
	err = s.Client.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: cacheOwnerLeaseName(component.Name)}, &lease)
	if apierrors.IsNotFound(err) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	if lease.Labels[ComponentUIDLabel] != string(component.UID) || !metav1.IsControlledBy(&lease, component) {
		return status, nil
	}
	// Retain the last reported usage while a stopped component keeps its storage.
	status.LastHeartbeat = lease.Spec.RenewTime
	status.CacheBytes, _ = strconv.ParseInt(lease.Annotations[cacheBytesAnnotation], 10, 64)
	status.CleanupResult = lease.Annotations[cacheCleanupResultAnnotation]
	if !cacheWorkloadReady(component) || status.ReadyReplicas != 1 || !cacheOwnerLeaseValid(&lease, component, max(component.Generation, 1), time.Now()) {
		return status, nil
	}
	var maintenance coordinationv1.Lease
	err = s.Client.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: cacheGCLeaseName(component.Name)}, &maintenance)
	if err != nil && !apierrors.IsNotFound(err) {
		return status, err
	}
	status.Maintenance = metav1.IsControlledBy(&maintenance, component) && time.Now().Before(cacheLeaseDeadline(&maintenance))
	status.Available = !status.Maintenance
	return status, nil
}

func (s *AdminServer) saveComponent(ctx context.Context, component *api.CodespaceComponent, body adminComponentWrite, creating bool) error {
	previous := component.Spec
	component.Spec = body.Spec
	component.Spec.DisplayName = strings.TrimSpace(component.Spec.DisplayName)
	if err := component.Validate(); err != nil {
		return apierrors.NewBadRequest(err.Error())
	}
	if !creating && previous.Role != body.Spec.Role {
		return apierrors.NewBadRequest("component role is immutable")
	}
	if !creating && previous.Cache != nil && component.Spec.Cache != nil && previous.Cache.Storage.Driver != component.Spec.Cache.Storage.Driver {
		return apierrors.NewBadRequest("cache storage driver is immutable")
	}
	if component.Spec.Role == configpkg.RoleGateway {
		if _, err := gatewayComponentConfig(component); err != nil {
			return apierrors.NewBadRequest(err.Error())
		}
		gateway := component.Spec.Gateway
		if gateway.HTTPExposure.Mode == "ingress" {
			if err := gatewayIngressClassAvailable(ctx, s.Client, gateway.HTTPExposure.Ingress.ClassName); err != nil {
				return apierrors.NewBadRequest(err.Error())
			}
			switch tls := gateway.HTTPExposure.Ingress.TLS; tls.Source {
			case "secret":
				ready, err := gatewayTLSSecretReady(ctx, s.Client, s.Namespace, tls.SecretName)
				if err != nil {
					return err
				}
				if !ready {
					return apierrors.NewBadRequest(fmt.Sprintf("TLS secret %q is unavailable or incomplete", tls.SecretName))
				}
			case "certManager":
				if err := gatewayIssuerAvailable(ctx, s.Client, s.Namespace, tls.Issuer); err != nil {
					return apierrors.NewBadRequest(err.Error())
				}
			}
		}
	} else if component.Spec.Cache.Storage.Driver == "filesystem" {
		if err := s.validateCacheVolume(ctx, component, previous.Cache); err != nil {
			return err
		}
	}
	if body.S3AccessKey != "" && (component.Spec.Cache == nil || component.Spec.Cache.Storage.Driver != "s3") {
		return apierrors.NewBadRequest("S3 credentials require S3 storage")
	}
	if (body.S3AccessKey == "") != (body.S3SecretKey == "") {
		return apierrors.NewBadRequest("S3 access key and secret key must be configured together")
	}
	var err error
	if creating {
		err = s.Client.Create(ctx, component)
	} else {
		err = s.Client.Update(ctx, component)
	}
	if err != nil || body.S3AccessKey == "" {
		return err
	}
	// The controller may create the Secret between committing the component and saving S3 credentials.
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		_, err := reconcileComponentCredential(ctx, s.Client, s.Namespace, component, body.S3AccessKey, body.S3SecretKey)
		return err
	})
}

func (s *AdminServer) validateCacheVolume(ctx context.Context, component *api.CodespaceComponent, previous *api.CacheComponentSpec) error {
	storage := component.Spec.Cache.Storage
	var claim corev1.PersistentVolumeClaim
	err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: component.Name}, &claim)
	if err == nil {
		if previous == nil || !metav1.IsControlledBy(&claim, component) || claim.Labels[ComponentUIDLabel] != string(component.UID) {
			return apierrors.NewConflict(corev1.Resource("persistentvolumeclaims"), component.Name, fmt.Errorf("cache volume ownership conflicts"))
		}
		assigned := ptr.Deref(claim.Spec.StorageClassName, "")
		if previous.Storage.StorageClassName != storage.StorageClassName || (storage.StorageClassName != "" && assigned != storage.StorageClassName) {
			return apierrors.NewBadRequest(fmt.Sprintf("cache storage class cannot be changed after PVC creation; existing class is %q", assigned))
		}
		// An administrator may have expanded the PVC outside the console.
		if previous.Storage.VolumeSize != storage.VolumeSize {
			size, err := storage.VolumeCapacity()
			if err != nil {
				return apierrors.NewBadRequest(err.Error())
			}
			if claim.Spec.Resources.Requests.Storage().Cmp(size) > 0 {
				return apierrors.NewBadRequest("cannot shrink a cache volume; reduce the maximum cache size instead")
			}
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	if storage.StorageClassName != "" {
		var class storagev1.StorageClass
		if err := s.Client.Get(ctx, types.NamespacedName{Name: storage.StorageClassName}, &class); err != nil {
			return apierrors.NewBadRequest(fmt.Sprintf("storage class %q is unavailable: %v", storage.StorageClassName, err))
		}
		return nil
	}
	var classes storagev1.StorageClassList
	if err := s.Client.List(ctx, &classes); err != nil {
		return err
	}
	for _, class := range classes.Items {
		if isDefaultStorageClass(class.Annotations) {
			return nil
		}
	}
	return apierrors.NewBadRequest("filesystem cache requires an available StorageClass or a cluster default StorageClass")
}

func generateGatewayHostKey() ([]byte, error) {
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), nil
}
