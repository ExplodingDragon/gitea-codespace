// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package cache implements the OCI registry cache and its Manager control boundary.
package cache

import (
	"context"
	"time"

	configpkg "gitea.dev/codespace/internal/config"
)

// Control lets Manager coordinate writer leases and cleanup grants in Kubernetes.
// The registry accesses storage directly while its permit is valid.
type Control interface {
	ClaimCache(context.Context, Owner) (Claim, error)
	HeartbeatCache(context.Context, Owner, Status) (time.Time, error)
	ReleaseCache(Owner)
	BeginCacheGC(context.Context, Owner, bool) (GCGrant, error)
	CompleteCacheGC(context.Context, Owner, GCGrant) error
}

// Session is the Manager-approved scope for one registry credential.
type Session struct {
	CacheID   string                `json:"cache_id"`
	Namespace string                `json:"namespace"`
	Policy    configpkg.CachePolicy `json:"policy"`
	ExpiresAt time.Time             `json:"expires_at"`
}

// Owner identifies one registry writer across control stream reconnects.
type Owner struct {
	CacheID string
	ID      string
}

// Claim pairs Manager configuration and mounted keys with a single stream's permit.
type Claim struct {
	Config       configpkg.CacheConfig
	RegistryKey  string
	TokenKey     []byte
	Disconnected <-chan error
	ExpiresAt    time.Time
}

// Status is the small, manager-visible status snapshot for one cache.
type Status struct {
	CacheBytes    int64
	MirrorBytes   int64
	CleanupResult string
}

// GCGrant authorizes one local storage collection pass.
type GCGrant struct {
	CacheID string
	ID      string
	// ReadyAt is the earliest time at which credentials issued before the
	// maintenance freeze have expired. Until then, an in-flight push may still
	// submit its manifest after uploading a blob.
	ReadyAt   time.Time
	ExpiresAt time.Time
}
