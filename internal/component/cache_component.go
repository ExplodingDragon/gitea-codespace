// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package component connects managed Gateway and Cache workloads to the Manager.
package component

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	cachepkg "gitea.dev/codespace/internal/cache"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"gitea.dev/codespace/internal/rpc/component/v1/componentv1connect"
)

const cacheControlAckTimeout = 5 * time.Second

type cacheControlStream interface {
	Send(*componentv1.CacheControlRequest) error
	Receive() (*componentv1.CacheControlResponse, error)
}

// CacheComponentClient uses one ordered sequence across control connections.
// A registry keeps its writer ID even when its Manager connection changes.
type CacheComponentClient struct {
	Client          componentv1connect.ComponentServiceClient `json:"-"`
	SecretDirectory string                                    `json:"-"`

	mu       sync.Mutex
	active   *cacheConnection
	sequence uint64
}

type cacheConnection struct {
	owner    cachepkg.Owner
	revision int64
	stream   cacheControlStream
	ctx      context.Context
	cancel   context.CancelCauseFunc
	sendMu   sync.Mutex
	mu       sync.Mutex
	waiters  map[uint64]chan *componentv1.CacheControlResponse
}

// ClaimCache opens a new stream. Only the service loop replaces connections;
// maintenance uses the current connection and never acquires a lease itself.
func (c *CacheComponentClient) ClaimCache(ctx context.Context, owner cachepkg.Owner) (cachepkg.Claim, error) {
	var claim cachepkg.Claim
	c.mu.Lock()
	if c.active != nil {
		c.active.cancel(context.Canceled)
		c.active = nil
	}
	c.sequence++
	sequence := c.sequence
	c.mu.Unlock()

	streamCtx, cancel := context.WithCancelCause(ctx)
	defer func() {
		if claim.Disconnected == nil {
			cancel(context.Canceled)
		}
	}()
	stream, err := c.Client.CacheControl(streamCtx)
	if err != nil {
		return cachepkg.Claim{}, err
	}
	sent := time.Now()
	timer := time.AfterFunc(cacheControlAckTimeout, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	if err := stream.Send(&componentv1.CacheControlRequest{SessionId: owner.ID, Sequence: sequence}); err != nil && !errors.Is(err, io.EOF) {
		return cachepkg.Claim{}, fmt.Errorf("send cache claim %d: %w", sequence, err)
	}
	response, err := stream.Receive()
	if !timer.Stop() {
		return cachepkg.Claim{}, fmt.Errorf("cache claim %d: %w", sequence, context.DeadlineExceeded)
	}
	if err != nil {
		return cachepkg.Claim{}, fmt.Errorf("cache claim %d: %w", sequence, err)
	}
	deadline := sent.Add(time.Duration(response.PermitValidForMilliseconds)*time.Millisecond - time.Second)
	if response.Sequence != sequence || response.Config.GetId() != owner.CacheID || !response.Config.GetEnabled() || !time.Now().Before(deadline) {
		return cachepkg.Claim{}, connect.NewError(connect.CodeFailedPrecondition, "cache claim is not valid")
	}
	claim.Config, err = cacheConfigFromProto(response.Config)
	if err != nil {
		return cachepkg.Claim{}, err
	}
	directory := c.SecretDirectory
	if directory == "" {
		directory = "/var/run/codespace/cache"
	}
	registryKey, err := os.ReadFile(filepath.Join(directory, "registry-key"))
	if err != nil {
		return cachepkg.Claim{}, err
	}
	claim.RegistryKey = string(registryKey)
	claim.TokenKey, err = os.ReadFile(filepath.Join(directory, "token-key"))
	if err != nil {
		return cachepkg.Claim{}, err
	}
	if claim.Config.Storage.Driver == "s3" {
		access, err := os.ReadFile(filepath.Join(directory, "s3-access-key"))
		if err != nil {
			return cachepkg.Claim{}, err
		}
		secret, err := os.ReadFile(filepath.Join(directory, "s3-secret-key"))
		if err != nil {
			return cachepkg.Claim{}, err
		}
		claim.Config.Storage.S3.AccessKey, claim.Config.Storage.S3.SecretKey = string(access), string(secret)
	}
	if err := claim.Config.Validate(); err != nil {
		return cachepkg.Claim{}, err
	}
	conn := &cacheConnection{
		owner: owner, revision: claim.Config.Revision,
		ctx: streamCtx, cancel: cancel, stream: stream,
		waiters: make(map[uint64]chan *componentv1.CacheControlResponse),
	}
	c.mu.Lock()
	c.active = conn
	c.mu.Unlock()
	disconnected := make(chan error, 1)
	go func() {
		conn.cancel(conn.receive())
		disconnected <- context.Cause(streamCtx)
		_ = stream.Close()
	}()
	claim.ExpiresAt, claim.Disconnected = deadline, disconnected
	return claim, nil
}

func (conn *cacheConnection) receive() error {
	for {
		response, err := conn.stream.Receive()
		if err != nil {
			return err
		}
		if config := response.Config; config != nil && (!config.Enabled || config.Revision != conn.revision || config.Id != conn.owner.CacheID) {
			return connect.NewError(connect.CodeFailedPrecondition, "cache configuration changed")
		}
		if response.PermitValidForMilliseconds <= 0 {
			continue
		}
		conn.mu.Lock()
		waiter := conn.waiters[response.Sequence]
		delete(conn.waiters, response.Sequence)
		conn.mu.Unlock()
		if waiter != nil {
			waiter <- response
		}
	}
}

func (c *CacheComponentClient) send(ctx context.Context, owner cachepkg.Owner, request *componentv1.CacheControlRequest) (*componentv1.CacheControlResponse, time.Time, error) {
	c.mu.Lock()
	conn := c.active
	c.mu.Unlock()
	if conn == nil || conn.owner != owner {
		return nil, time.Time{}, fmt.Errorf("cache control connection is unavailable")
	}
	// Assign sequence numbers in wire order, but allow a heartbeat to be
	// sent while maintenance is waiting for its own acknowledgment.
	conn.sendMu.Lock()
	c.mu.Lock()
	if err := context.Cause(conn.ctx); err != nil {
		c.mu.Unlock()
		conn.sendMu.Unlock()
		return nil, time.Time{}, err
	}
	c.sequence++
	request.SessionId, request.Sequence = owner.ID, c.sequence
	c.mu.Unlock()
	waiter := make(chan *componentv1.CacheControlResponse, 1)
	conn.mu.Lock()
	conn.waiters[request.Sequence] = waiter
	conn.mu.Unlock()
	defer func() {
		conn.mu.Lock()
		delete(conn.waiters, request.Sequence)
		conn.mu.Unlock()
	}()
	sent := time.Now()
	timer := time.AfterFunc(cacheControlAckTimeout, func() { conn.cancel(fmt.Errorf("cache request %d: %w", request.Sequence, context.DeadlineExceeded)) })
	defer timer.Stop()
	err := conn.stream.Send(request)
	conn.sendMu.Unlock()
	if err != nil && !errors.Is(err, io.EOF) {
		conn.cancel(fmt.Errorf("send cache request %d: %w", request.Sequence, err))
	}
	select {
	case <-ctx.Done():
		return nil, time.Time{}, ctx.Err()
	case <-conn.ctx.Done():
		return nil, time.Time{}, context.Cause(conn.ctx)
	case response := <-waiter:
		deadline := sent.Add(time.Duration(response.PermitValidForMilliseconds)*time.Millisecond - time.Second)
		if !timer.Stop() || !time.Now().Before(deadline) {
			return nil, time.Time{}, context.DeadlineExceeded
		}
		return response, deadline, nil
	}
}

func (c *CacheComponentClient) HeartbeatCache(ctx context.Context, owner cachepkg.Owner, status cachepkg.Status) (time.Time, error) {
	_, deadline, err := c.send(ctx, owner, &componentv1.CacheControlRequest{Status: &componentv1.CacheStatus{
		CacheBytes: status.CacheBytes, MirrorBytes: status.MirrorBytes, CleanupResult: status.CleanupResult,
	}})
	return deadline, err
}

func (c *CacheComponentClient) ReleaseCache(owner cachepkg.Owner) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != nil && c.active.owner == owner {
		c.active.cancel(context.Canceled)
		c.active = nil
	}
}

// BeginCacheGC obtains a time-bounded maintenance grant from Manager.
func (c *CacheComponentClient) BeginCacheGC(ctx context.Context, owner cachepkg.Owner, startIfIdle bool) (cachepkg.GCGrant, error) {
	response, _, err := c.send(ctx, owner, &componentv1.CacheControlRequest{Maintenance: &componentv1.CacheControlRequest_BeginGc{BeginGc: &componentv1.CacheGCRequest{StartIfIdle: startIfIdle}}})
	if err != nil {
		return cachepkg.GCGrant{}, err
	}
	grant := response.GcGrant
	if grant == nil {
		return cachepkg.GCGrant{}, nil
	}
	if grant.CacheId != owner.CacheID || grant.Id == "" || grant.ReadyAtUnixMilliseconds <= 0 || grant.ExpiresAtUnixMilliseconds <= grant.ReadyAtUnixMilliseconds {
		return cachepkg.GCGrant{}, fmt.Errorf("cache GC grant is incomplete")
	}
	return cachepkg.GCGrant{CacheID: grant.CacheId, ID: grant.Id, ReadyAt: time.UnixMilli(grant.ReadyAtUnixMilliseconds), ExpiresAt: time.UnixMilli(grant.ExpiresAtUnixMilliseconds)}, nil
}

// CompleteCacheGC releases a maintenance grant after cleanup.
func (c *CacheComponentClient) CompleteCacheGC(ctx context.Context, owner cachepkg.Owner, grant cachepkg.GCGrant) error {
	_, _, err := c.send(ctx, owner, &componentv1.CacheControlRequest{Maintenance: &componentv1.CacheControlRequest_CompleteGc{CompleteGc: &componentv1.CacheGCComplete{GrantId: grant.ID}}})
	return err
}

var _ cachepkg.Control = (*CacheComponentClient)(nil)
