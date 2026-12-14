// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cache

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"gitea.dev/codespace/internal/healthcheck"
	"gitea.dev/codespace/internal/transport"
)

const cacheStorageScanTimeout = 5 * time.Minute

// RunOptions identifies the cache component and its mounted TLS identity.
type RunOptions struct {
	ID                   string
	CertificateDirectory string
}

// Run keeps one cache component synchronized with its Manager configuration.
func Run(ctx context.Context, output io.Writer, control Control, options RunOptions, health *healthcheck.State) error {
	if options.ID == "" || options.CertificateDirectory == "" {
		return fmt.Errorf("cache ID and Registry certificate directory are required")
	}
	if health == nil {
		return fmt.Errorf("cache health state is required")
	}
	defer health.NotReady()
	tlsConfig, err := transport.ServerCertificate(options.CertificateDirectory)
	if err != nil {
		return err
	}
	owner := Owner{CacheID: options.ID, ID: uuid.NewV4().String()}
	var lastUnavailable string
	var lastUnavailableLog time.Time
	for ctx.Err() == nil {
		// Reuse the ID if the initial reply was lost after Manager acquired
		// the Lease. A stopped registry always starts with a new writer ID.
		claim, err := control.ClaimCache(ctx, owner)
		if err == nil {
			err = runCacheInstance(ctx, output, control, owner, claim, tlsConfig, health)
			owner.ID = uuid.NewV4().String()
		} else if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			owner.ID = uuid.NewV4().String()
		}
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			err = errors.New("cache registry stopped unexpectedly")
		}
		switch connect.CodeOf(err) {
		case connect.CodeUnauthenticated, connect.CodePermissionDenied:
			return fmt.Errorf("cache Manager authorization revoked: %w", err)
		}
		errorText := err.Error()
		if errorText != lastUnavailable || time.Since(lastUnavailableLog) >= time.Minute {
			slog.Warn("Cache registry unavailable", "cache_id", options.ID, "error", err)
			lastUnavailable, lastUnavailableLog = errorText, time.Now()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	return nil
}

func runCacheInstance(parent context.Context, output io.Writer, control Control, owner Owner, claim Claim, tlsConfig *tls.Config, health *healthcheck.State) (resultErr error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	defer control.ReleaseCache(owner)
	config := claim.Config
	id := config.ID
	// The watchdog runs independently of storage initialization, maintenance,
	// and blocked RPCs. A late renewal cannot revive an expired writer.
	expired := errors.New("cache writer permit expired")
	permit := time.AfterFunc(time.Until(claim.ExpiresAt), func() { cancel(expired) })
	defer permit.Stop()
	cache, err := newRegistryCache(ctx, config, claim.RegistryKey, claim.TokenKey)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, cache.Close()) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", config.Listen)
	if err != nil {
		return fmt.Errorf("listen cache registry %s: %w", config.Listen, err)
	}
	defer func() { _ = listener.Close() }()
	server := &http.Server{
		Handler:           cache.handler,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 * 1024,
	}
	server.BaseContext = func(_ net.Listener) context.Context { return ctx }
	stopServer := context.AfterFunc(ctx, func() {
		health.NotReady()
		_ = server.Close()
	})
	defer stopServer()
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.ServeTLS(listener, "", "") }()
	maintenanceDone := make(chan struct{})
	go func() { defer close(maintenanceDone); cache.maintain(ctx, control, owner) }()
	health.Ready()
	_, _ = fmt.Fprintf(output, "codespace %s registry %s listening on %s\n", config.Role, id, listener.Addr())
	defer func() {
		health.NotReady()
		cancel(nil)
		_ = server.Close()
		<-maintenanceDone
	}()
	// Publish status as soon as the storage probe and listener are ready.
	heartbeat := time.NewTimer(0)
	defer heartbeat.Stop()
	var disconnected time.Time
	var retry <-chan time.Time
	for {
		var deadline time.Time
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil
			}
			return context.Cause(ctx)
		case err := <-serveDone:
			if ctx.Err() == nil {
				return err
			}
			continue
		case err = <-claim.Disconnected:
		case <-retry:
			retry = nil
			var next Claim
			next, err = control.ClaimCache(ctx, owner)
			if err == nil {
				if next.Config.Revision != config.Revision || !next.Config.Enabled {
					return fmt.Errorf("cache configuration changed")
				}
				deadline, claim.Disconnected = next.ExpiresAt, next.Disconnected
			}
		case <-heartbeat.C:
			cache.statusMu.Lock()
			status := cache.status
			cache.statusMu.Unlock()
			deadline, err = control.HeartbeatCache(ctx, owner, status)
		}
		if ctx.Err() != nil {
			continue
		}
		if err != nil {
			switch connect.CodeOf(err) {
			case connect.CodePermissionDenied, connect.CodeUnauthenticated, connect.CodeFailedPrecondition, connect.CodeResourceExhausted, connect.CodeNotFound:
				return err
			}
			if disconnected.IsZero() {
				disconnected = time.Now()
				slog.Warn("Cache control disconnected", "cache_id", id, "permit_remaining", time.Until(claim.ExpiresAt), "error", err)
			}
			claim.Disconnected = nil
			heartbeat.Stop()
			retry = time.After(time.Second)
			continue
		}
		if !time.Now().Before(claim.ExpiresAt) || !time.Now().Before(deadline) || !permit.Reset(time.Until(deadline)) {
			return expired
		}
		claim.ExpiresAt = deadline
		heartbeat.Reset(5 * time.Second)
		if !disconnected.IsZero() {
			slog.Info("Cache control restored", "cache_id", id, "disconnected_for", time.Since(disconnected))
			disconnected = time.Time{}
		}
	}
}

func (c *registryCache) maintain(ctx context.Context, control Control, owner Owner) {
	interval := 5 * time.Minute
	if c.gcInterval > 0 {
		interval = min(interval, max(2*time.Second, c.gcInterval))
	}
	var delay time.Duration
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = interval
		// Recover a pending freeze before scanning, even for an empty store.
		grant, err := control.BeginCacheGC(ctx, owner, false)
		if err != nil {
			delay = min(interval, time.Minute)
		} else {
			err = c.runMaintenance(ctx, control, owner, grant)
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("Cache maintenance failed", "cache_id", c.id, "error", err)
		}
	}
}

func (c *registryCache) runMaintenance(ctx context.Context, control Control, owner Owner, grant GCGrant) error {
	if grant.ID == "" {
		scanCtx, stopScan := context.WithTimeout(ctx, cacheStorageScanTimeout)
		scan, err := c.scanStorage(scanCtx)
		stopScan()
		if err != nil {
			return fmt.Errorf("scan cache storage: %w", err)
		}
		if !scan.needsCleanup || c.gcInterval <= 0 || time.Now().Before(c.lastCleanup.Add(c.gcInterval)) {
			return nil
		}
		grant, err = control.BeginCacheGC(ctx, owner, true)
		if err != nil || grant.ID == "" {
			return err
		}
	}
	// Let uploads using credentials issued before the freeze finish before pruning.
	deadline := grant.ExpiresAt.Add(-5 * time.Second)
	if grant.ReadyAt.IsZero() || !grant.ReadyAt.Before(deadline) || !time.Now().Before(deadline) {
		return control.CompleteCacheGC(ctx, owner, grant)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(grant.ReadyAt)):
	}
	gcCtx, stop := context.WithDeadline(ctx, deadline)
	err := c.prune(gcCtx)
	stop()
	if ctx.Err() != nil {
		// A replacement writer can resume the pending maintenance window.
		return ctx.Err()
	}
	return errors.Join(err, control.CompleteCacheGC(ctx, owner, grant))
}
