// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gateway

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"gitea.dev/codespace/internal/healthcheck"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"gitea.dev/codespace/internal/rpc/component/v1/componentv1connect"
	"gitea.dev/codespace/internal/transport"
	"github.com/stretchr/testify/require"
)

type stalledGatewayManager struct {
	componentv1connect.UnimplementedComponentServiceHandler
	reports chan *componentv1.GatewayControlRequest
}

func (s *stalledGatewayManager) GatewayControl(ctx context.Context, stream componentv1connect.ComponentServiceGatewayControlServerStream) error {
	report, err := stream.Receive()
	if err != nil {
		return err
	}
	s.reports <- report
	if report.Sequence > 1 {
		return connect.NewError(connect.CodePermissionDenied, "gateway removed")
	}
	// Neither a configuration push nor an unrelated acknowledgment is a reply.
	if err := stream.Send(&componentv1.GatewayControlResponse{Sequence: report.Sequence, Config: &componentv1.GatewayConfigurationSnapshot{}}); err != nil {
		return err
	}
	if err := stream.Send(&componentv1.GatewayControlResponse{Sequence: report.Sequence + 1, PermitValidForMilliseconds: 30000}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestGatewayReconnectsAfterMissingConfirmationUntilRevoked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := &stalledGatewayManager{reports: make(chan *componentv1.GatewayControlRequest, 2)}
		server := connect.NewServer()
		componentv1connect.RegisterComponentServiceHandler(server, manager)
		client := componentv1connect.NewComponentServiceClient(connect.NewClient(connectinprocess.New(server)))
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		start := time.Now()
		err := Run(ctx, io.Discard, client, &transport.FileCertificates{}, &healthcheck.State{})
		require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		require.Equal(t, gatewayControlAckTimeout+time.Second, time.Since(start))
		first, next := <-manager.reports, <-manager.reports
		require.Equal(t, first.SessionId, next.SessionId)
		require.Equal(t, first.Sequence+1, next.Sequence)
	})
}
