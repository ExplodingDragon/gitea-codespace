// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"

	dockerunits "github.com/docker/go-units"
)

// CacheUpstreamID hashes the entire host, including any port, into an OCI path segment.
func CacheUpstreamID(host string) string {
	digest := sha256.Sum256([]byte(host))
	return hex.EncodeToString(digest[:])
}

// CacheConfig is the validated runtime configuration for a managed registry cache.
type CacheConfig struct {
	Role       string                                `json:"role"`
	ID         string                                `json:"id"`
	Name       string                                `json:"name"`
	Revision   int64                                 `json:"revision,string"`
	Enabled    bool                                  `json:"enabled"`
	Listen     string                                `json:"listen"`
	Storage    CacheStorageConfig                    `json:"storage"`
	MaxSize    string                                `json:"max_size"`
	MaxAge     Duration                              `json:"max_age"`
	GCInterval Duration                              `json:"gc_interval"`
	Upstreams  map[string]RuntimeCacheUpstreamConfig `json:"upstreams"`
}

// RuntimeCacheUpstreamConfig stores repository allow patterns for one upstream registry.
type RuntimeCacheUpstreamConfig struct {
	Allow []string `json:"allow"`
}

// CacheStorageConfig selects one Distribution storage driver.
type CacheStorageConfig struct {
	Driver       string        `json:"driver"`
	Path         string        `json:"path"`
	MinFreeSpace string        `json:"min_free_space"`
	S3           CacheS3Config `json:"s3"`
}

// CacheS3Config uses node IAM when explicit credentials are empty.
type CacheS3Config struct {
	Endpoint       string `json:"endpoint"`
	Region         string `json:"region"`
	Bucket         string `json:"bucket"`
	Prefix         string `json:"prefix"`
	ForcePathStyle bool   `json:"force_path_style"`
	AccessKey      string `json:"access_key,omitempty"`
	SecretKey      string `json:"secret_key,omitempty"`
}

// ValidCacheID reports whether an identifier is safe for component routing and storage paths.
func ValidCacheID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, ch := range id {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

// ValidateRole ensures the registry opens storage only for its intended role.
func (c CacheConfig) ValidateRole() error {
	switch c.Role {
	case RoleImageMirror:
		if len(c.Upstreams) == 0 {
			return fmt.Errorf("image mirror requires at least one upstream")
		}
	case RoleBuildCache:
		if len(c.Upstreams) != 0 {
			return fmt.Errorf("upstreams are only valid for image mirrors")
		}
	default:
		return fmt.Errorf("invalid cache role %q", c.Role)
	}
	return nil
}

// Validate checks a complete cache configuration before it reaches the registry process.
func (c CacheConfig) Validate() error {
	if err := c.ValidateRole(); err != nil {
		return err
	}
	if !ValidCacheID(c.ID) || strings.TrimSpace(c.Name) == "" || len(c.Name) > 100 {
		return fmt.Errorf("cache ID and name are required")
	}
	if c.Revision < 1 {
		return fmt.Errorf("cache revision must be positive")
	}
	if c.Storage.Driver != "filesystem" && c.Storage.Driver != "s3" {
		return fmt.Errorf("cache storage driver must be filesystem or s3")
	}
	if c.Storage.Driver == "filesystem" {
		if c.Storage.Path == "" {
			return fmt.Errorf("cache storage path is required")
		}
		if strings.TrimSpace(c.MaxSize) == "" || strings.TrimSpace(c.Storage.MinFreeSpace) == "" {
			return fmt.Errorf("filesystem cache maximum size and minimum free space are required")
		}
	}
	if c.Storage.Driver == "s3" {
		if c.Storage.S3.Endpoint != "" {
			if err := validateS3Endpoint(c.Storage.S3.Endpoint); err != nil {
				return fmt.Errorf("S3 endpoint: %w", err)
			}
		}
		for _, component := range strings.Split(c.Storage.S3.Prefix, "/") {
			if component == "." || component == ".." {
				return fmt.Errorf("S3 prefix must use explicit directory names")
			}
		}
		if c.Storage.S3.Bucket == "" || c.Storage.S3.Region == "" {
			return fmt.Errorf("S3 bucket and region are required")
		}
		if (c.Storage.S3.AccessKey == "") != (c.Storage.S3.SecretKey == "") {
			return fmt.Errorf("S3 access key and secret key must be configured together")
		}
		if c.Storage.MinFreeSpace != "" {
			return fmt.Errorf("free space applies to filesystem storage")
		}
	}
	if err := validateListenAddress(c.Listen); err != nil {
		return fmt.Errorf("cache.listen: %w", err)
	}
	if _, _, err := c.StorageLimits(); err != nil {
		return err
	}
	if c.MaxAge.ToStdlib() <= 0 || c.GCInterval.ToStdlib() <= 0 {
		return fmt.Errorf("cache retention durations must be positive")
	}
	for host, upstream := range c.Upstreams {
		if err := validateCacheUpstream(host, upstream.Allow); err != nil {
			return fmt.Errorf("cache.upstreams: %w", err)
		}
	}
	return nil
}

// StorageLimits converts the configured cache size and free space reserve to bytes.
func (c CacheConfig) StorageLimits() (maxBytes, minFreeBytes int64, err error) {
	if c.MaxSize != "" {
		maxBytes, err = dockerunits.RAMInBytes(c.MaxSize)
		if err != nil || maxBytes <= 0 {
			return 0, 0, fmt.Errorf("cache.max_size must be positive")
		}
	}
	if c.Storage.MinFreeSpace != "" {
		minFreeBytes, err = dockerunits.RAMInBytes(c.Storage.MinFreeSpace)
		if err != nil || minFreeBytes <= 0 {
			return 0, 0, fmt.Errorf("cache min_free_space must be a positive size")
		}
	}
	return maxBytes, minFreeBytes, nil
}

func validateCacheUpstream(host string, allow []string) error {
	if host != strings.ToLower(strings.TrimSpace(host)) || strings.Contains(host, "://") {
		return fmt.Errorf("registry %q must be a lowercase registry host", host)
	}
	parsedRegistry, err := url.Parse("https://" + host)
	if err != nil || parsedRegistry.Host != host || parsedRegistry.Path != "" || strings.Trim(parsedRegistry.Hostname(), ".") == "" {
		return fmt.Errorf("registry %q is invalid", host)
	}
	if len(allow) == 0 {
		return fmt.Errorf("registry %q requires at least one repository pattern", host)
	}
	for _, pattern := range allow {
		trimmed := strings.TrimSpace(pattern)
		if pattern != trimmed || pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "..") {
			return fmt.Errorf("registry %q contains invalid pattern %q", host, pattern)
		}
		if strings.Count(pattern, "*") > 1 || strings.Contains(pattern, "*") && !strings.HasSuffix(pattern, "*") {
			return fmt.Errorf("registry %q pattern %q must only use a trailing wildcard", host, pattern)
		}
	}
	return nil
}

func validateS3Endpoint(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("must be an absolute HTTP or HTTPS URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("must not contain credentials, query, or fragment")
	}
	if strings.Trim(parsed.Path, "/") != "" {
		return fmt.Errorf("must not contain a path; use the S3 prefix for object paths")
	}
	return nil
}
