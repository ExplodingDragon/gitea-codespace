// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"testing"
	"time"

	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"github.com/stretchr/testify/require"
)

func TestExecutionPermitTimingAndReconnect(t *testing.T) {
	var permit Permit
	permit.Reconnect()
	now := time.Now()
	session, sequence, err := permit.Request(7, now)
	require.NoError(t, err)
	response := &agentv1.ControlResponse{SessionId: session, Sequence: sequence, PermitValidForMilliseconds: 1000, OperationRversion: 7}
	deadline, err := permit.Accept(response, now.Add(900*time.Millisecond))
	require.NoError(t, err)
	require.Equal(t, now.Add(time.Second), deadline)

	permit.Reconnect()
	require.True(t, permit.Valid(7, now.Add(950*time.Millisecond)))
	require.False(t, permit.Valid(7, now.Add(time.Second)))
	_, err = permit.Accept(response, now.Add(950*time.Millisecond))
	require.ErrorContains(t, err, "current request")
	session, sequence, err = permit.Request(7, now.Add(950*time.Millisecond))
	require.NoError(t, err)
	require.True(t, permit.Valid(7, now.Add(999*time.Millisecond)))
	response.SessionId, response.Sequence = session, sequence
	deadline, err = permit.Accept(response, now.Add(980*time.Millisecond))
	require.NoError(t, err)
	require.Equal(t, now.Add(1950*time.Millisecond), deadline)

	// A new operation needs its own grant even while the old grant is valid.
	session, sequence, err = permit.Request(8, now.Add(990*time.Millisecond))
	require.NoError(t, err)
	require.False(t, permit.Valid(8, now.Add(990*time.Millisecond)))
	response.SessionId, response.Sequence = session, sequence
	_, err = permit.Accept(response, now.Add(995*time.Millisecond))
	require.ErrorContains(t, err, "current operation")
	response.OperationRversion = 8
	_, err = permit.Accept(response, now.Add(995*time.Millisecond))
	require.NoError(t, err)
	response.PermitValidForMilliseconds = 0
	_, err = permit.Accept(response, now.Add(time.Second))
	require.ErrorContains(t, err, "canceled")
	require.False(t, permit.Valid(8, now.Add(time.Second)))

	session, sequence, err = permit.Request(8, now.Add(2*time.Second))
	require.NoError(t, err)
	response.PermitValidForMilliseconds = 1000
	_, err = permit.Accept(response, now.Add(2*time.Second))
	require.ErrorContains(t, err, "current request")
	response.SessionId, response.Sequence = session, sequence
	_, err = permit.Accept(response, now.Add(3*time.Second))
	require.ErrorContains(t, err, "expired")
}
