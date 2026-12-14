// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	configpkg "gitea.dev/codespace/internal/config"
	"gitea.dev/codespace/internal/healthcheck"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/stretchr/testify/require"
)

func TestCacheAuthenticationExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := []byte(strings.Repeat("t", 32))
		reader := &registryCache{id: "test", role: configpkg.RoleBuildCache, tokenKey: key}
		token, err := SignCredential(key, "test", "repository", time.Now().Add(time.Second))
		require.NoError(t, err)
		_, err = reader.verifyToken(token)
		require.NoError(t, err)
		time.Sleep(time.Second / 2)
		_, err = reader.verifyToken(token)
		require.NoError(t, err)
		_, err = reader.verifyToken(token + "x")
		require.Error(t, err)
		time.Sleep(time.Second / 2)
		_, err = reader.verifyToken(token)
		require.Error(t, err, "a cached credential expires at its original deadline")
	})
}

func TestCacheServiceLosesWriterPermit(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		name := "revoked"
		if stalled {
			name = "heartbeat blocked until expiry"
		}
		t.Run(name, func(t *testing.T) {
			control := &fakeCacheControl{
				heartbeatErr:   connect.NewError(connect.CodeFailedPrecondition, "cache service ownership lost"),
				stallHeartbeat: stalled, heartbeatSignal: make(chan struct{}, 1),
			}
			if stalled {
				control.permitDuration = 500 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := startTestRegistry(t, ctx, control, &healthcheck.State{})
			select {
			case err := <-done:
				require.NotEmpty(t, control.heartbeatSignal)
				if stalled {
					require.ErrorContains(t, err, "cache writer permit expired")
				} else {
					require.ErrorIs(t, err, control.heartbeatErr)
				}
				require.Empty(t, control.owner.ID)
			case <-ctx.Done():
				t.Fatal("registry did not stop after losing its writer permit")
			}
		})
	}
}

func startTestRegistry(t *testing.T, ctx context.Context, control *fakeCacheControl, health *healthcheck.State) <-chan error {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	control.claim = Claim{
		Config: configpkg.CacheConfig{
			ID: "test", Role: configpkg.RoleBuildCache, Enabled: true, Listen: "127.0.0.1:0",
			Storage: configpkg.CacheStorageConfig{Driver: "filesystem", Path: t.TempDir()},
		},
		RegistryKey: "test-key", TokenKey: []byte(strings.Repeat("t", 32)),
	}
	owner := Owner{CacheID: "test", ID: "writer"}
	claim, err := control.ClaimCache(ctx, owner)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- runCacheInstance(ctx, io.Discard, control, owner, claim, server.TLS.Clone(), health) }()
	return done
}

// fakeCacheControl models the Manager contract. Manager integration tests cover
// lease and revision conditions against Kubernetes resources.
type fakeCacheControl struct {
	mu              sync.Mutex
	claim           Claim
	owner           Owner
	heartbeatErr    error
	permitDuration  time.Duration
	stallHeartbeat  bool
	heartbeatSignal chan struct{}
	gcGrant         GCGrant
	beginSignal     chan struct{}
	completeSignal  chan struct{}
	completeCount   int
	reconnected     chan struct{}
}

func (f *fakeCacheControl) ClaimCache(_ context.Context, owner Owner) (Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.owner.ID != "" {
		if owner != f.owner {
			return Claim{}, errors.New("writer replaced")
		}
		f.heartbeatErr = nil
		close(f.reconnected)
	}
	duration := f.permitDuration
	if duration == 0 {
		duration = 15 * time.Second
	}
	f.owner = owner
	f.claim.ExpiresAt = time.Now().Add(duration)
	return f.claim, nil
}

func (f *fakeCacheControl) HeartbeatCache(ctx context.Context, owner Owner, _ Status) (time.Time, error) {
	if f.heartbeatSignal != nil {
		select {
		case f.heartbeatSignal <- struct{}{}:
		default:
		}
	}
	if f.stallHeartbeat {
		<-ctx.Done()
		return time.Time{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if owner.ID == "" || owner.ID != f.owner.ID {
		return time.Time{}, errors.New("cache service ownership lost")
	}
	if f.heartbeatErr != nil {
		return time.Time{}, f.heartbeatErr
	}
	return time.Now().Add(15 * time.Second), nil
}

func TestCacheServiceKeepsRegistryDuringTransientControlFailure(t *testing.T) {
	control := &fakeCacheControl{
		heartbeatErr: errors.New("temporary Manager outage"), reconnected: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	health := &healthcheck.State{}
	done := startTestRegistry(t, ctx, control, health)
	select {
	case <-control.reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("cache heartbeat did not recover")
	}
	recorder := httptest.NewRecorder()
	health.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	cancel()
	require.NoError(t, <-done)
}

func (f *fakeCacheControl) ReleaseCache(owner Owner) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if owner.ID == f.owner.ID {
		f.owner = Owner{}
	}
}

func (f *fakeCacheControl) BeginCacheGC(context.Context, Owner, bool) (GCGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beginSignal != nil {
		close(f.beginSignal)
		f.beginSignal = nil
	}
	return f.gcGrant, nil
}

func (f *fakeCacheControl) CompleteCacheGC(context.Context, Owner, GCGrant) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCount++
	f.gcGrant = GCGrant{}
	if f.completeSignal != nil {
		close(f.completeSignal)
		f.completeSignal = nil
	}
	return nil
}

func TestCacheMaintenanceGrant(t *testing.T) {
	for _, complete := range []bool{false, true} {
		name := "canceled"
		if complete {
			name = "completed"
		}
		t.Run(name, func(t *testing.T) {
			driver, err := filesystem.FromParameters(map[string]any{"rootdirectory": t.TempDir()})
			require.NoError(t, err)
			synctest.Test(t, func(t *testing.T) {
				readyAt := time.Now().Add(time.Minute)
				control := &fakeCacheControl{
					gcGrant:     GCGrant{CacheID: "test", ID: "grant", ReadyAt: readyAt, ExpiresAt: readyAt.Add(time.Minute)},
					beginSignal: make(chan struct{}), completeSignal: make(chan struct{}),
				}
				beginSignal, completeSignal := control.beginSignal, control.completeSignal
				cache := &registryCache{id: "test", gcInterval: time.Hour, drivers: map[string]storagedriver.StorageDriver{"": driver}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				go func() { cache.maintain(ctx, control, Owner{CacheID: "test", ID: "writer"}); close(done) }()
				<-beginSignal
				synctest.Wait()
				control.mu.Lock()
				completed := control.completeCount
				control.mu.Unlock()
				require.Zero(t, completed)
				if complete {
					<-completeSignal
					require.Equal(t, readyAt, time.Now())
				}
				cancel()
				<-done
				if complete {
					require.Equal(t, 1, control.completeCount)
					require.Empty(t, control.gcGrant.ID)
				} else {
					require.Zero(t, control.completeCount)
					require.Equal(t, "grant", control.gcGrant.ID)
				}
			})
		})
	}
}
