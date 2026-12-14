// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"testing"
	"time"

	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"github.com/stretchr/testify/require"
)

func TestRuntimeActivityTrackerRequiresFreshIdleGateway(t *testing.T) {
	tracker := &RuntimeActivityTracker{}
	report := &gatewayActivityReport{key: gatewayActivityKey{componentUID: "gateway", instance: "pod"}}
	start := time.Now()
	settings := &codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: 10, InteractionGeneration: 1}
	require.NoError(t, tracker.ObserveSettings("site", "runtime", settings, start))

	_, ready := tracker.IdleRequest("site", "runtime", "gateway", true, start)
	require.False(t, ready)
	require.NoError(t, tracker.replaceGateway(report, gatewayActivity{}, start))
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start)
	require.False(t, ready)
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(9*time.Second))
	require.False(t, ready)
	observed, ready := tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(10*time.Second))
	require.True(t, ready)
	require.Equal(t, settings, observed)

	tracker.ObserveInteraction("site", "runtime", 2, start.Add(11*time.Second))
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(12*time.Second))
	require.False(t, ready)
	require.NoError(t, tracker.replaceGateway(report, gatewayActivity{}, start.Add(12*time.Second)))
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(20*time.Second))
	require.False(t, ready)
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(30*time.Second))
	require.True(t, ready)

	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(12*time.Second+gatewayPermitTTL))
	require.False(t, ready)
}

func TestRuntimeActivityTrackerWaitsForDisconnectedGatewayPermit(t *testing.T) {
	tracker := &RuntimeActivityTracker{}
	report := &gatewayActivityReport{key: gatewayActivityKey{componentUID: "gateway", instance: "pod"}}
	start := time.Now()
	settings := &codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: 1, InteractionGeneration: 1}
	require.NoError(t, tracker.ObserveSettings("site", "runtime", settings, start))
	other := &gatewayActivityReport{key: gatewayActivityKey{componentUID: "gateway", instance: "pod-2"}}
	require.NoError(t, tracker.replaceGateway(report, gatewayActivity{counts: map[string]int64{"runtime": 1}}, start.Add(5*time.Second)))
	require.NoError(t, tracker.replaceGateway(other, gatewayActivity{}, start.Add(5*time.Second)))
	tracker.releaseGateway(report)

	_, ready := tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(gatewayPermitTTL+4*time.Second))
	require.False(t, ready)
	require.NoError(t, tracker.replaceGateway(other, gatewayActivity{}, start.Add(gatewayPermitTTL+5*time.Second)))
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(gatewayPermitTTL+5*time.Second))
	require.False(t, ready)
	require.NoError(t, tracker.replaceGateway(other, gatewayActivity{}, start.Add(gatewayPermitTTL+6*time.Second)))
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, start.Add(gatewayPermitTTL+6*time.Second))
	require.True(t, ready)
}

func TestRuntimeActivityTrackerAppliesIdleStopOutcomes(t *testing.T) {
	tracker := &RuntimeActivityTracker{}
	report := &gatewayActivityReport{key: gatewayActivityKey{componentUID: "gateway", instance: "pod"}}
	now := time.Now()
	require.NoError(t, tracker.ObserveSettings("site", "runtime", &codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: 1, InteractionGeneration: 1}, now))
	require.NoError(t, tracker.replaceGateway(report, gatewayActivity{}, now))
	_, ready := tracker.IdleRequest("site", "runtime", "gateway", true, now)
	require.False(t, ready)
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, now.Add(time.Second))
	require.True(t, ready)

	response := &codespacev1.RequestIdleStopResponse{Outcome: &codespacev1.RequestIdleStopResponse_ObservationChanged{ObservationChanged: &codespacev1.IdleStopObservationChanged{RuntimeSettings: &codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: 5, InteractionGeneration: 2}}}}
	require.NoError(t, tracker.IdleStopResult("site", "runtime", response, now.Add(time.Second)))
	require.NoError(t, tracker.replaceGateway(report, gatewayActivity{}, now.Add(2*time.Second)))
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, now.Add(6*time.Second))
	require.False(t, ready)
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, now.Add(11*time.Second))
	require.True(t, ready)

	response = &codespacev1.RequestIdleStopResponse{Outcome: &codespacev1.RequestIdleStopResponse_Pending{Pending: &codespacev1.IdleStopPending{}}}
	require.NoError(t, tracker.IdleStopResult("site", "runtime", response, now.Add(11*time.Second)))
	_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, now.Add(12*time.Second))
	require.False(t, ready)
}

func TestRuntimeActivityTrackerSettingsPreserveNewerInteraction(t *testing.T) {
	for name, fromResponse := range map[string]bool{"settings": false, "idle stop response": true} {
		t.Run(name, func(t *testing.T) {
			tracker := &RuntimeActivityTracker{}
			report := &gatewayActivityReport{key: gatewayActivityKey{componentUID: "gateway", instance: "pod"}}
			now := time.Now()
			tracker.ObserveInteraction("site", "runtime", 3, now)
			settings := &codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: 5, InteractionGeneration: 2}
			if fromResponse {
				require.NoError(t, tracker.IdleStopResult("site", "runtime", &codespacev1.RequestIdleStopResponse{
					Outcome: &codespacev1.RequestIdleStopResponse_ObservationChanged{ObservationChanged: &codespacev1.IdleStopObservationChanged{RuntimeSettings: settings}},
				}, now))
			} else {
				require.NoError(t, tracker.ObserveSettings("site", "runtime", settings, now))
			}
			require.NoError(t, tracker.replaceGateway(report, gatewayActivity{}, now))
			_, ready := tracker.IdleRequest("site", "runtime", "gateway", true, now)
			require.False(t, ready)
			_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, now.Add(5*time.Second))
			require.False(t, ready)

			settings.InteractionGeneration = 3
			require.NoError(t, tracker.ObserveSettings("site", "runtime", settings, now.Add(5*time.Second)))
			require.NoError(t, tracker.replaceGateway(report, gatewayActivity{}, now.Add(5*time.Second)))
			_, ready = tracker.IdleRequest("site", "runtime", "gateway", true, now.Add(5*time.Second))
			require.False(t, ready)
			require.NoError(t, tracker.ObserveSettings("site", "runtime", settings, now.Add(7*time.Second)))
			observed, ready := tracker.IdleRequest("site", "runtime", "gateway", true, now.Add(10*time.Second))
			require.True(t, ready)
			require.Equal(t, settings, observed)
		})
	}
}
