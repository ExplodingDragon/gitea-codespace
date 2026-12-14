// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package component

import (
	"fmt"
	"slices"
	"time"

	configpkg "gitea.dev/codespace/internal/config"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
)

// CacheConfigToProto serializes the settings for an image mirror or build cache.
func CacheConfigToProto(config configpkg.CacheConfig) *componentv1.CacheConfiguration {
	result := &componentv1.CacheConfiguration{
		Role: config.Role, Id: config.ID, Name: config.Name, Revision: config.Revision, Enabled: config.Enabled,
		Listen: config.Listen, MaxSize: config.MaxSize,
		MaxAgeMilliseconds: config.MaxAge.ToStdlib().Milliseconds(), GcIntervalMilliseconds: config.GCInterval.ToStdlib().Milliseconds(),
		Storage:   &componentv1.CacheStorageConfiguration{Driver: config.Storage.Driver, Path: config.Storage.Path, MinFreeSpace: config.Storage.MinFreeSpace},
		Upstreams: make(map[string]*componentv1.CacheUpstreamConfiguration, len(config.Upstreams)),
	}
	if config.Storage.Driver == "s3" {
		result.Storage.S3 = &componentv1.CacheS3Configuration{
			Endpoint: config.Storage.S3.Endpoint, Region: config.Storage.S3.Region, Bucket: config.Storage.S3.Bucket,
			Prefix: config.Storage.S3.Prefix, ForcePathStyle: config.Storage.S3.ForcePathStyle,
		}
	}
	for host, upstream := range config.Upstreams {
		result.Upstreams[host] = &componentv1.CacheUpstreamConfiguration{Allow: slices.Clone(upstream.Allow)}
	}
	return result
}

func cacheConfigFromProto(config *componentv1.CacheConfiguration) (configpkg.CacheConfig, error) {
	if config == nil || config.Storage == nil {
		return configpkg.CacheConfig{}, fmt.Errorf("cache configuration is incomplete")
	}
	result := configpkg.CacheConfig{
		Role: config.Role, ID: config.Id, Name: config.Name, Revision: config.Revision, Enabled: config.Enabled, Listen: config.Listen,
		MaxSize:    config.MaxSize,
		MaxAge:     configpkg.Duration(time.Duration(config.MaxAgeMilliseconds) * time.Millisecond),
		GCInterval: configpkg.Duration(time.Duration(config.GcIntervalMilliseconds) * time.Millisecond),
		Storage:    configpkg.CacheStorageConfig{Driver: config.Storage.Driver, Path: config.Storage.Path, MinFreeSpace: config.Storage.MinFreeSpace},
		Upstreams:  make(map[string]configpkg.RuntimeCacheUpstreamConfig, len(config.Upstreams)),
	}
	if config.Storage.S3 != nil {
		result.Storage.S3 = configpkg.CacheS3Config{
			Endpoint: config.Storage.S3.Endpoint, Region: config.Storage.S3.Region, Bucket: config.Storage.S3.Bucket,
			Prefix: config.Storage.S3.Prefix, ForcePathStyle: config.Storage.S3.ForcePathStyle,
		}
	}
	for host, upstream := range config.Upstreams {
		if upstream == nil {
			return configpkg.CacheConfig{}, fmt.Errorf("cache upstream %q is missing", host)
		}
		result.Upstreams[host] = configpkg.RuntimeCacheUpstreamConfig{Allow: slices.Clone(upstream.Allow)}
	}
	return result, nil
}
