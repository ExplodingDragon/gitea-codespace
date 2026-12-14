// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package component

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	cachepkg "gitea.dev/codespace/internal/cache"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"github.com/stretchr/testify/require"
)

type cacheTestStream struct {
	ctx       context.Context
	requests  chan *componentv1.CacheControlRequest
	responses chan *componentv1.CacheControlResponse
}

func (s *cacheTestStream) Send(request *componentv1.CacheControlRequest) error {
	select {
	case s.requests <- request:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *cacheTestStream) Receive() (*componentv1.CacheControlResponse, error) {
	select {
	case response := <-s.responses:
		return response, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func TestCacheMaintenanceAndHeartbeatShareControl(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		stream := &cacheTestStream{ctx: ctx, requests: make(chan *componentv1.CacheControlRequest), responses: make(chan *componentv1.CacheControlResponse)}
		owner := cachepkg.Owner{CacheID: "cache", ID: "session"}
		conn := &cacheConnection{ctx: ctx, cancel: cancel, owner: owner, stream: stream, waiters: make(map[uint64]chan *componentv1.CacheControlResponse)}
		client := &CacheComponentClient{active: conn}
		go func() { cancel(conn.receive()) }()
		maintenance := make(chan error, 1)
		go func() {
			_, err := client.BeginCacheGC(ctx, owner, true)
			maintenance <- err
		}()
		gc := <-stream.requests
		require.True(t, gc.GetBeginGc().GetStartIfIdle())
		type heartbeatResult struct {
			deadline time.Time
			err      error
		}
		result := make(chan heartbeatResult, 1)
		heartbeat := func() {
			deadline, err := client.HeartbeatCache(t.Context(), owner, cachepkg.Status{CacheBytes: 10})
			result <- heartbeatResult{deadline, err}
		}
		sent := time.Now()
		go heartbeat()
		report := <-stream.requests
		require.Equal(t, gc.Sequence+1, report.Sequence)
		require.EqualValues(t, 10, report.Status.CacheBytes)
		time.Sleep(4 * time.Second)
		stream.responses <- &componentv1.CacheControlResponse{Sequence: report.Sequence, PermitValidForMilliseconds: 30000}
		ack := <-result
		require.NoError(t, ack.err)
		require.Equal(t, sent.Add(29*time.Second), ack.deadline)
		stream.responses <- &componentv1.CacheControlResponse{Sequence: report.Sequence, PermitValidForMilliseconds: 30000}
		synctest.Wait()
		require.Empty(t, maintenance)
		stream.responses <- &componentv1.CacheControlResponse{Sequence: gc.Sequence, PermitValidForMilliseconds: 30000}
		require.NoError(t, <-maintenance)
		// A blocked write must cancel the stream as well as the request.
		go heartbeat()
		require.ErrorIs(t, (<-result).err, context.DeadlineExceeded)
		synctest.Wait()
		require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
		require.Empty(t, conn.waiters)
	})
}
