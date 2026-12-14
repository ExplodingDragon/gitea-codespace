// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
)

const (
	gatewayPermitTTL     = 30 * time.Second
	idleStopRetryDelay   = 5 * time.Second
	idleStopPendingDelay = 30 * time.Second
)

type gatewayActivityKey struct {
	componentUID string
	instance     string
}

// Both views come from one full report. Auto-stop counts include SSH, while
// browser renewal requires the exact workspace session identity.
type gatewayActivity struct {
	counts      map[string]int64
	sessions    map[string]*componentv1.WorkspaceSessionActivity
	idleTimeout time.Duration
}

type gatewayActivityReport struct {
	gatewayActivity
	reported      time.Time
	permitUntil   time.Time
	connected     bool
	key           gatewayActivityKey
	firstSequence uint64
}

type runtimeActivity struct {
	siteUID               string
	idleTimeoutSeconds    int64
	interactionGeneration int64
	hasPolicy             bool
	activityAfter         time.Time
	idleSince             time.Time
	retryAt               time.Time
}

// RuntimeActivityTracker joins ephemeral Gateway sessions with Gitea's
// authoritative auto-stop policy for the current Manager leader term.
type RuntimeActivityTracker struct {
	mu          sync.Mutex
	firstReport time.Time
	gateways    map[gatewayActivityKey]*gatewayActivityReport
	runtimes    map[string]*runtimeActivity
}

func (t *RuntimeActivityTracker) ObserveSettings(siteUID, runtimeKey string, settings *codespacev1.EffectiveCodespaceRuntimeSettings, now time.Time) error {
	if siteUID == "" || runtimeKey == "" || validateRuntimeSettings(settings) != nil {
		return fmt.Errorf("invalid effective Runtime settings")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.runtimeLocked(siteUID, runtimeKey).applySettings(settings, now)
	return nil
}

func (t *RuntimeActivityTracker) ObserveInteraction(siteUID, runtimeKey string, generation int64, now time.Time) {
	if siteUID == "" || runtimeKey == "" || generation < 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.runtimeLocked(siteUID, runtimeKey)
	if generation <= state.interactionGeneration {
		return
	}
	state.interactionGeneration = generation
	state.activityAfter = now
	state.idleSince = time.Time{}
	state.retryAt = time.Time{}
}

// A full report replaces the previous stream for this replica. Its initial
// sequence also orders two reconnects whose first requests arrive out of order.
func (t *RuntimeActivityTracker) replaceGateway(report *gatewayActivityReport, activity gatewayActivity, now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.gateways == nil {
		t.gateways = make(map[gatewayActivityKey]*gatewayActivityReport)
		t.firstReport = now
	}
	current := t.gateways[report.key]
	if current != report && (!report.reported.IsZero() || current != nil && current.firstSequence >= report.firstSequence) {
		return connect.NewError(connect.CodeCanceled, "gateway control stream was replaced")
	}
	t.pruneGatewaysLocked(now)
	report.gatewayActivity, report.reported, report.connected = activity, now, true
	report.permitUntil = now.Add(gatewayPermitTTL)
	t.gateways[report.key] = report
	return nil
}

func (t *RuntimeActivityTracker) releaseGateway(report *gatewayActivityReport) {
	t.mu.Lock()
	defer t.mu.Unlock()
	report.connected = false
}

// A disconnected replica can still prove recent browser activity after its
// permit expires. Auto-stop only uses counts covered by a current permit.
func (t *RuntimeActivityTracker) pruneGatewaysLocked(now time.Time) {
	for key, report := range t.gateways {
		if !report.connected && !now.Before(report.permitUntil) && now.Sub(report.reported) >= report.idleTimeout {
			delete(t.gateways, key)
		}
	}
}

func (t *RuntimeActivityTracker) IdleRequest(siteUID, runtimeKey, gatewayUID string, eligible bool, now time.Time) (*codespacev1.EffectiveCodespaceRuntimeSettings, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.runtimes[runtimeKey]
	if state == nil || state.siteUID != siteUID || !state.hasPolicy || state.idleTimeoutSeconds == 0 || !eligible {
		if state != nil {
			state.idleSince = time.Time{}
			state.retryAt = time.Time{}
		}
		return nil, false
	}
	fresh, uncertain, sessions := false, false, int64(0)
	for key, report := range t.gateways {
		if key.componentUID != gatewayUID || !now.Before(report.permitUntil) {
			continue
		}
		if !report.connected {
			uncertain = true
			continue
		}
		if !report.reported.Before(state.activityAfter) {
			fresh = true
			sessions += report.counts[runtimeKey]
		}
	}
	if uncertain || !fresh || sessions > 0 {
		state.idleSince = time.Time{}
		state.retryAt = time.Time{}
		return nil, false
	}
	if state.idleSince.IsZero() {
		state.idleSince = now
		return nil, false
	}
	if now.Sub(state.idleSince) < time.Duration(state.idleTimeoutSeconds)*time.Second || now.Before(state.retryAt) {
		return nil, false
	}
	state.retryAt = now.Add(idleStopRetryDelay)
	return &codespacev1.EffectiveCodespaceRuntimeSettings{
		IdleTimeoutSeconds:    state.idleTimeoutSeconds,
		InteractionGeneration: state.interactionGeneration,
	}, true
}

func (t *RuntimeActivityTracker) IdleStopResult(siteUID, runtimeKey string, response *codespacev1.RequestIdleStopResponse, now time.Time) error {
	if response == nil {
		return fmt.Errorf("idle stop response is missing")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.runtimes[runtimeKey]
	if state == nil || state.siteUID != siteUID {
		return nil
	}
	switch outcome := response.Outcome.(type) {
	case *codespacev1.RequestIdleStopResponse_Pending:
		if outcome.Pending == nil {
			return fmt.Errorf("idle stop pending result is invalid")
		}
		state.retryAt = now.Add(idleStopPendingDelay)
	case *codespacev1.RequestIdleStopResponse_ObservationChanged:
		settings := outcome.ObservationChanged.GetRuntimeSettings()
		if validateRuntimeSettings(settings) != nil {
			return fmt.Errorf("idle stop observation is invalid")
		}
		state.applySettings(settings, now)
		state.retryAt = time.Time{}
	case *codespacev1.RequestIdleStopResponse_NotApplicable:
		if outcome.NotApplicable == nil {
			return fmt.Errorf("idle stop not-applicable result is invalid")
		}
		state.idleSince = time.Time{}
		state.retryAt = now.Add(idleStopRetryDelay)
	default:
		return fmt.Errorf("idle stop response outcome is missing")
	}
	return nil
}

func (s *runtimeActivity) applySettings(settings *codespacev1.EffectiveCodespaceRuntimeSettings, now time.Time) {
	if settings.InteractionGeneration < s.interactionGeneration {
		return
	}
	changed := !s.hasPolicy || settings.IdleTimeoutSeconds != s.idleTimeoutSeconds || settings.InteractionGeneration != s.interactionGeneration
	s.idleTimeoutSeconds = settings.IdleTimeoutSeconds
	s.interactionGeneration = settings.InteractionGeneration
	s.hasPolicy = true
	if changed || settings.IdleTimeoutSeconds == 0 {
		s.activityAfter = now
		s.idleSince = time.Time{}
		s.retryAt = time.Time{}
	}
}

func validateRuntimeSettings(settings *codespacev1.EffectiveCodespaceRuntimeSettings) error {
	if settings == nil || settings.InteractionGeneration < 0 || settings.IdleTimeoutSeconds < 0 {
		return fmt.Errorf("invalid effective Runtime settings")
	}
	return nil
}

func (t *RuntimeActivityTracker) IdleStopFailed(runtimeKey string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if state := t.runtimes[runtimeKey]; state != nil {
		state.retryAt = now.Add(idleStopRetryDelay)
	}
}

func (t *RuntimeActivityTracker) RetainSite(siteUID string, current map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for runtimeKey, state := range t.runtimes {
		if state.siteUID == siteUID && !current[runtimeKey] {
			delete(t.runtimes, runtimeKey)
		}
	}
}

func (t *RuntimeActivityTracker) runtimeLocked(siteUID, runtimeKey string) *runtimeActivity {
	if t.runtimes == nil {
		t.runtimes = make(map[string]*runtimeActivity)
	}
	state := t.runtimes[runtimeKey]
	if state == nil || state.siteUID != siteUID {
		state = &runtimeActivity{siteUID: siteUID}
		t.runtimes[runtimeKey] = state
	}
	return state
}
