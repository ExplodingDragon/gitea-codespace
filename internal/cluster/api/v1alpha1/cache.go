// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v1alpha1

import (
	"fmt"
	"slices"

	configpkg "gitea.dev/codespace/internal/config"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// CacheRegistryPort and CacheStoragePath are shared by the registry and its Pod.
const (
	CacheRegistryPort int32 = 8443
	CacheStoragePath        = "/var/lib/codespace-cache"
)

// CacheConfig builds the same registry configuration for admission and delivery.
func (c *CodespaceComponent) CacheConfig() (configpkg.CacheConfig, error) {
	cache := c.Spec.Cache
	if !configpkg.IsCacheRole(c.Spec.Role) || cache == nil || c.Spec.Gateway != nil {
		return configpkg.CacheConfig{}, fmt.Errorf("cache component requires only Cache settings")
	}
	if err := validateOutboundProxy(cache.Proxy); err != nil {
		return configpkg.CacheConfig{}, err
	}
	maxAge, err := configpkg.ParseComponentDuration(cache.MaxAge, "cache maximum age")
	if err != nil {
		return configpkg.CacheConfig{}, err
	}
	gcInterval, err := configpkg.ParseComponentDuration(cache.GCInterval, "cache cleanup interval")
	if err != nil {
		return configpkg.CacheConfig{}, err
	}
	upstreams := make(map[string]configpkg.RuntimeCacheUpstreamConfig, len(cache.Upstreams))
	for host, upstream := range cache.Upstreams {
		upstreams[host] = configpkg.RuntimeCacheUpstreamConfig{Allow: slices.Clone(upstream.Allow)}
	}
	cfg := configpkg.CacheConfig{
		ID: c.Name, Name: c.Spec.DisplayName, Role: c.Spec.Role, Revision: max(c.Generation, 1),
		Listen: fmt.Sprintf(":%d", CacheRegistryPort), Enabled: cache.Enabled, MaxSize: cache.MaxSize,
		MaxAge: maxAge, GCInterval: gcInterval, Upstreams: upstreams,
		Storage: configpkg.CacheStorageConfig{
			Driver: cache.Storage.Driver, Path: CacheStoragePath, MinFreeSpace: cache.Storage.MinFreeSpace,
			S3: configpkg.CacheS3Config{
				Endpoint: cache.Storage.S3.Endpoint, Region: cache.Storage.S3.Region, Bucket: cache.Storage.S3.Bucket,
				Prefix: cache.Storage.S3.Prefix, ForcePathStyle: cache.Storage.S3.ForcePathStyle,
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		return configpkg.CacheConfig{}, fmt.Errorf("invalid cache configuration: %w", err)
	}
	if err := cache.Storage.validate(cfg); err != nil {
		return configpkg.CacheConfig{}, err
	}
	return cfg, nil
}

// VolumeCapacity returns the requested filesystem PVC size, independent of the cache retention limit.
func (storage CacheStorage) VolumeCapacity() (resource.Quantity, error) {
	size, err := resource.ParseQuantity(storage.VolumeSize)
	if err != nil || size.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("filesystem cache requires a positive volume size")
	}
	return size, nil
}

func (storage CacheStorage) validate(cfg configpkg.CacheConfig) error {
	switch storage.Driver {
	case "filesystem":
		volumeSize, err := storage.VolumeCapacity()
		if err != nil {
			return err
		}
		if storage.StorageClassName != "" && len(validation.IsDNS1123Subdomain(storage.StorageClassName)) != 0 {
			return fmt.Errorf("cache storage class name is invalid")
		}
		maxSize, minFreeSpace, err := cfg.StorageLimits()
		if err != nil {
			return err
		}
		if maxSize > volumeSize.Value()-minFreeSpace {
			return fmt.Errorf("cache maximum size and minimum free space must fit within the volume")
		}
		if storage.S3 != (CacheS3Storage{}) {
			return fmt.Errorf("filesystem cache cannot select S3 storage settings")
		}
	case "s3":
		if storage.VolumeSize != "" || storage.StorageClassName != "" || storage.MinFreeSpace != "" {
			return fmt.Errorf("S3 cache cannot select filesystem storage settings")
		}
	}
	return nil
}
