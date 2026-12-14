// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gateway

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGatewaySharedAuthorizationHasIndependentWaiters(t *testing.T) {
	for _, cached := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			controller := newAccessController(accessConfig{ValidationMaxInflight: 1})
			key := gatewayAuthorizationKey{kind: gatewayAuthorizationKindEndpoint, siteUID: "site", userID: 1, runtimeKey: "runtime", endpointID: "web"}
			complete := make(chan struct{})
			calls := 0
			validate := func(ctx context.Context) (gatewayAccessDecision, error) {
				calls++
				select {
				case <-complete:
					return gatewayAccessDecision{Allowed: true}, nil
				case <-ctx.Done():
					return gatewayAccessDecision{}, ctx.Err()
				}
			}
			lookup := func(ctx context.Context) error {
				var decision gatewayAccessDecision
				var err error
				if cached {
					decision, err = controller.validateAccess(ctx, key, time.Now(), validate)
				} else {
					decision, err = controller.validateAccessUncached(ctx, key, validate)
				}
				if err == nil && !decision.Allowed {
					return fmt.Errorf("unexpected authorization result: decision=%+v", decision)
				}
				return err
			}
			leader, cancel := context.WithCancel(t.Context())
			defer cancel()
			leaderResult := make(chan error, 1)
			go func() { leaderResult <- lookup(leader) }()
			synctest.Wait()
			followerResult := make(chan error, 1)
			go func() { followerResult <- lookup(t.Context()) }()
			synctest.Wait()
			cancel()
			require.ErrorIs(t, <-leaderResult, context.Canceled)
			close(complete)
			require.NoError(t, <-followerResult)
			require.Equal(t, 1, calls)
			require.Equal(t, cached, controller.cache.IsAllowed(key, time.Now()))
		})
	}
}

func TestGatewaySharedAuthorizationTimeoutReleasesCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller := newAccessController(accessConfig{ValidationMaxInflight: 1})
		key := gatewayAuthorizationKey{kind: gatewayAuthorizationKindPublic, siteUID: "site", runtimeKey: "runtime", endpointID: "web"}
		_, err := controller.validateAccessUncached(t.Context(), key, func(ctx context.Context) (gatewayAccessDecision, error) {
			<-ctx.Done()
			return gatewayAccessDecision{}, ctx.Err()
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		decision, err := controller.validateAccessUncached(t.Context(), key, func(context.Context) (gatewayAccessDecision, error) {
			return gatewayAccessDecision{Allowed: true}, nil
		})
		require.NoError(t, err)
		require.True(t, decision.Allowed)
	})
}

func TestGatewayAccessStateIsScopedBySite(t *testing.T) {
	controller := newAccessController(accessConfig{
		AllowedTTL:                      time.Minute,
		MaxInflightTotal:                4,
		PublicMaxConnectionsPerEndpoint: 1,
		PublicMaxConnectionsPerIP:       4,
		ValidationMaxInflight:           4,
	})
	now := time.Unix(100, 0)
	validations := 0
	validate := func(context.Context) (gatewayAccessDecision, error) {
		validations++
		return gatewayAccessDecision{Allowed: true}, nil
	}
	for _, siteUID := range []string{"site-1", "site-1", "site-2"} {
		key := gatewayAuthorizationKey{kind: gatewayAuthorizationKindPublic, siteUID: siteUID, runtimeKey: "runtime", endpointID: "web"}
		decision, err := controller.validateAccess(t.Context(), key, now, validate)
		if err != nil || !decision.Allowed {
			t.Fatalf("validate site %q: decision=%#v err=%v", siteUID, decision, err)
		}
	}
	if validations != 2 {
		t.Fatalf("validation calls = %d, want 2", validations)
	}

	first, status := controller.reservePublic("site-1", "runtime", "web", "192.0.2.1")
	if status != 0 {
		t.Fatalf("reserve first site: status %d", status)
	}
	defer first.Release()
	if _, status := controller.reservePublic("site-1", "runtime", "web", "192.0.2.2"); status != http.StatusTooManyRequests {
		t.Fatalf("reserve duplicate site: status %d", status)
	}
	second, status := controller.reservePublic("site-2", "runtime", "web", "192.0.2.2")
	if status != 0 {
		t.Fatalf("reserve second site: status %d", status)
	}
	second.Release()
}

func TestGatewayConfirmedDenialInvalidatesPositiveAuthorization(t *testing.T) {
	controller := newAccessControllerFromConfig(validGatewayConfig())
	now := time.Now()
	validations := 0
	allowed := true
	validate := func(context.Context) (gatewayAccessDecision, error) {
		validations++
		return gatewayAccessDecision{Allowed: allowed, DeniedCategory: "permission_revoked"}, nil
	}

	key := gatewayAuthorizationKey{kind: gatewayAuthorizationKindPublic, siteUID: "site", runtimeKey: "runtime", endpointID: "web"}
	decision, err := controller.validateAccess(t.Context(), key, now, validate)
	require.NoError(t, err)
	require.True(t, decision.Allowed)
	require.Equal(t, 1, validations)

	allowed = false
	decision, err = controller.validateAccessUncached(t.Context(), key, validate)
	require.NoError(t, err)
	require.False(t, decision.Allowed)

	decision, err = controller.validateAccess(t.Context(), key, now.Add(time.Second), validate)
	require.NoError(t, err)
	require.False(t, decision.Allowed)
	require.Equal(t, 3, validations, "a confirmed denial must not reuse the earlier positive cache entry")
}

func TestGatewayAccessCacheEviction(t *testing.T) {
	now := time.Unix(100, 0)
	session := gatewaySession{siteUID: "site", userID: 1, runtimeKey: "runtime"}
	old, current, added := session.authorizationKey("old"), session.authorizationKey("current"), session.authorizationKey("added")
	for _, ttl := range []time.Duration{-time.Second, 10 * time.Second} {
		cache := newGatewayAccessCache(time.Minute)
		cache.maxKeys = 2
		cache.allowed[old] = now.Add(ttl)
		cache.allowed[current] = now.Add(30 * time.Second)
		cache.MarkAllowed(added, now)
		require.Equal(t, map[gatewayAuthorizationKey]time.Time{
			current: now.Add(30 * time.Second), added: now.Add(time.Minute),
		}, cache.allowed)
	}
}
