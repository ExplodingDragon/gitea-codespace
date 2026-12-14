// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceSessionActivityAcrossGatewayReplicas(t *testing.T) {
	start := time.Unix(100, 0)
	tracker := &RuntimeActivityTracker{}
	identity := &componentv1.WorkspaceSessionIdentity{SessionId: "browser", SiteUid: "site", UserId: 42, RuntimeKey: "site/42"}
	entry := &componentv1.WorkspaceSessionActivity{Identity: identity, Active: true, LastActiveUnixMilliseconds: start.UnixMilli()}
	activity := gatewayActivity{idleTimeout: time.Minute, sessions: map[string]*componentv1.WorkspaceSessionActivity{identity.SessionId: entry}}
	first := &gatewayActivityReport{key: gatewayActivityKey{componentUID: "gateway", instance: "a"}}
	second := &gatewayActivityReport{key: gatewayActivityKey{componentUID: "gateway", instance: "b"}, firstSequence: 1}
	require.NoError(t, tracker.replaceGateway(first, activity, start))
	require.NoError(t, tracker.replaceGateway(second, activity, start))

	now := start.Add(9 * time.Hour)
	require.NoError(t, tracker.replaceGateway(second, activity, now))
	renewable, err := tracker.lookupWorkspaceSession("gateway", identity, now)
	require.NoError(t, err)
	require.True(t, renewable)
	renewable, err = tracker.lookupWorkspaceSession("other-gateway", identity, now)
	require.NoError(t, err)
	require.False(t, renewable)
	other := &componentv1.WorkspaceSessionIdentity{SessionId: "browser", SiteUid: "site", UserId: 43, RuntimeKey: "site/42"}
	renewable, err = tracker.lookupWorkspaceSession("gateway", other, now)
	require.NoError(t, err)
	require.False(t, renewable)

	tracker.releaseGateway(second)
	_, err = tracker.lookupWorkspaceSession("gateway", identity, now.Add(time.Second))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	replacement := &gatewayActivityReport{key: second.key, firstSequence: 3}
	require.NoError(t, tracker.replaceGateway(replacement, activity, now.Add(2*time.Second)))
	tracker.releaseGateway(second)
	delayed := &gatewayActivityReport{key: second.key, firstSequence: 2}
	for _, stale := range []*gatewayActivityReport{second, delayed} {
		require.Equal(t, connect.CodeCanceled, connect.CodeOf(tracker.replaceGateway(stale, gatewayActivity{}, now.Add(3*time.Second))))
	}
	require.Same(t, replacement, tracker.gateways[second.key])
	require.True(t, replacement.connected)

	activity.sessions = map[string]*componentv1.WorkspaceSessionActivity{
		identity.SessionId: {Identity: identity, LastActiveUnixMilliseconds: now.Add(4 * time.Second).UnixMilli()},
	}
	require.NoError(t, tracker.replaceGateway(replacement, activity, now.Add(4*time.Second)))
	// Repeating a snapshot must not move the recorded last activity.
	require.NoError(t, tracker.replaceGateway(replacement, activity, now.Add(50*time.Second)))
	renewable, err = tracker.lookupWorkspaceSession("gateway", identity, now.Add(63*time.Second))
	require.NoError(t, err)
	require.True(t, renewable)
	renewable, err = tracker.lookupWorkspaceSession("gateway", identity, now.Add(64*time.Second))
	require.NoError(t, err)
	require.False(t, renewable)
}

func TestWorkspaceSessionActivityRecoveryAndPermitExpiry(t *testing.T) {
	start := time.Unix(100, 0)
	tracker := &RuntimeActivityTracker{}
	key := gatewayActivityKey{componentUID: "gateway", instance: "a"}
	identity := &componentv1.WorkspaceSessionIdentity{SessionId: "browser", SiteUid: "site", UserId: 42, RuntimeKey: "site/42"}
	owner := &gatewayActivityReport{key: key}
	require.NoError(t, tracker.replaceGateway(owner, gatewayActivity{}, start))
	_, err := tracker.lookupWorkspaceSession("gateway", identity, start.Add(time.Second))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	renewable, err := tracker.lookupWorkspaceSession("gateway", identity, start.Add(gatewayPermitTTL))
	require.NoError(t, err)
	require.False(t, renewable)

	entry := &componentv1.WorkspaceSessionActivity{Identity: identity, Active: true, LastActiveUnixMilliseconds: start.UnixMilli()}
	activity := gatewayActivity{idleTimeout: time.Minute, sessions: map[string]*componentv1.WorkspaceSessionActivity{identity.SessionId: entry}}
	require.NoError(t, tracker.replaceGateway(owner, activity, start.Add(time.Minute)))
	tracker.releaseGateway(owner)
	renewable, err = tracker.lookupWorkspaceSession("gateway", identity, start.Add(100*time.Second))
	require.NoError(t, err)
	require.True(t, renewable, "last known activity permits reconnection after losing a replica")
	renewable, err = tracker.lookupWorkspaceSession("gateway", identity, start.Add(2*time.Minute))
	require.NoError(t, err)
	require.False(t, renewable)
	require.Empty(t, tracker.gateways)
}
