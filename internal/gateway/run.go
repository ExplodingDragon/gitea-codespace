// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	componentpkg "gitea.dev/codespace/internal/component"
	"gitea.dev/codespace/internal/healthcheck"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"gitea.dev/codespace/internal/rpc/component/v1/componentv1connect"
	"gitea.dev/codespace/internal/transport"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
)

const (
	gatewayControlAckTimeout = 5 * time.Second

	gatewayHTTPMaxHeaderBytes = 64 * 1024
	gatewayHTTPReadHeaderTime = 10 * time.Second
)

type pendingWorkspaceActivity struct {
	registry *sessionRegistry
	revision uint64
	sequence uint64
	sentAt   time.Time
}

// Run serves the external HTTP and SSH protocols while Manager supplies
// configuration, authorization and current Runtime targets.
func Run(ctx context.Context, output io.Writer, client componentv1connect.ComponentServiceClient, certificates *transport.FileCertificates, health *healthcheck.State) error {
	if client == nil || output == nil || certificates == nil || health == nil {
		return fmt.Errorf("gateway dependencies are incomplete")
	}
	defer health.NotReady()
	var runtime *runningGateway
	var config *componentv1.GatewayConfigurationSnapshot
	var cancelStream context.CancelFunc
	defer func() {
		if cancelStream != nil {
			cancelStream()
		}
		runtime.stop()
	}()

	sessionID := uuid.NewV4().String()
	var sequence uint64
	var pending *pendingWorkspaceActivity
	var permitUntil, disconnected time.Time
	var expires, ackTimeout <-chan time.Time
	var reports chan *componentv1.GatewayControlRequest
	var responses chan *componentv1.GatewayControlResponse
	var failures chan error
	retry := time.After(0)
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	dirty := false
	for ctx.Err() == nil {
		var err error
		stage := "receive"
		var activityChanges, runtimeDone <-chan struct{}
		if runtime != nil {
			activityChanges, runtimeDone = runtime.sessions.ActivityChanges(), runtime.done
		}
		select {
		case <-ctx.Done():
			return nil
		case <-runtimeDone:
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("gateway listener stopped unexpectedly")
		case <-retry:
			retry = nil
			// Each stream owns its queues. Late replies from an old connection
			// cannot acknowledge the full report sent on its replacement.
			reports = make(chan *componentv1.GatewayControlRequest, 1)
			responses = make(chan *componentv1.GatewayControlResponse)
			failures = make(chan error, 2)
			streamCtx, cancel := context.WithCancel(ctx)
			cancelStream = cancel
			go runGatewayStream(streamCtx, client, reports, responses, failures)
			dirty = true
		case err = <-failures:
		case <-ackTimeout:
			stage, err = "acknowledgment", context.DeadlineExceeded
		case <-expires:
			stage, err = "permit", context.DeadlineExceeded
		case <-heartbeat.C:
			dirty = true
		case <-activityChanges:
			dirty = true
		case response := <-responses:
			now := time.Now()
			if !permitUntil.IsZero() && !now.Before(permitUntil) {
				stage, err = "permit", context.DeadlineExceeded
				break
			}
			if response.PermitValidForMilliseconds > 0 {
				if pending == nil || pending.sequence != response.Sequence {
					continue
				}
				deadline := pending.sentAt.Add(time.Duration(response.PermitValidForMilliseconds) * time.Millisecond)
				if !now.Before(deadline) || now.Sub(pending.sentAt) >= gatewayControlAckTimeout {
					stage, err = "acknowledgment", context.DeadlineExceeded
					break
				}
				permitUntil, expires = deadline, time.After(time.Until(deadline))
				if pending.registry != nil {
					pending.registry.acknowledgeWorkspaceActivity(pending.revision)
				}
				pending, ackTimeout = nil, nil
				if !disconnected.IsZero() {
					gatewayLog(ctx, slog.LevelInfo, "gateway_control_restored", slog.Uint64("sequence", sequence), slog.Duration("disconnected_for", now.Sub(disconnected)))
					disconnected = time.Time{}
				}
			}
			if response.Config == nil || permitUntil.IsZero() {
				break
			}
			if runtime != nil && proto.Equal(config, response.Config) {
				if err := runtime.routes.ReplaceSharedGatewayRuntimes(gatewayRuntimes(response.Runtimes)); err != nil {
					return err
				}
				break
			}
			runtime.stop()
			if !time.Now().Before(permitUntil) {
				stage, err = "permit", context.DeadlineExceeded
				break
			}
			runtime, err = startGateway(ctx, output, client, certificates, health, response)
			if err != nil {
				return err
			}
			config = response.Config
		}
		if err != nil {
			if cancelStream != nil {
				cancelStream()
			}
			if ctx.Err() != nil {
				return nil
			}
			if gatewayControlRevoked(err) {
				gatewayLog(ctx, slog.LevelError, "gateway_control_revoked", slog.Any("error", err), slog.Uint64("sequence", sequence))
				return err
			}
			if disconnected.IsZero() {
				disconnected = time.Now()
				gatewayLog(ctx, slog.LevelWarn, "gateway_control_disconnected", slog.String("stage", stage), slog.Uint64("sequence", sequence), slog.Any("error", err), slog.Duration("permit_remaining", max(0, time.Until(permitUntil))))
			}
			if !permitUntil.IsZero() && !time.Now().Before(permitUntil) {
				gatewayLog(ctx, slog.LevelError, "gateway_control_permit_expired", slog.Uint64("sequence", sequence))
				runtime.stop()
				runtime, config, expires, permitUntil = nil, nil, nil, time.Time{}
			}
			reports, responses, failures, pending, ackTimeout = nil, nil, nil, nil, nil
			retry = time.After(time.Second)
			continue
		}
		if reports == nil || pending != nil || !dirty {
			continue
		}
		sequence++
		request := &componentv1.GatewayControlRequest{SessionId: sessionID, Sequence: sequence}
		pending = &pendingWorkspaceActivity{sequence: sequence, sentAt: time.Now()}
		if runtime != nil {
			activity := runtime.sessions.Activity(pending.sentAt)
			request.ActiveSessions, request.WorkspaceSessions = activity.runtimes, activity.workspaces
			pending.registry, pending.revision = runtime.sessions, activity.revision
		}
		dirty = false
		ackTimeout = time.After(gatewayControlAckTimeout)
		reports <- request
	}
	return nil
}

// Keep both directions off the permit loop: a blocked HTTP/2 write must not
// prevent us from closing listeners or observing the Manager's rejection.
func runGatewayStream(ctx context.Context, client componentv1connect.ComponentServiceClient, reports <-chan *componentv1.GatewayControlRequest, responses chan<- *componentv1.GatewayControlResponse, failures chan<- error) {
	stream, err := client.GatewayControl(ctx)
	if err != nil {
		failures <- fmt.Errorf("open control stream: %w", err)
		return
	}
	go func() {
		defer stream.CloseSend()
		for {
			select {
			case <-ctx.Done():
				return
			case report := <-reports:
				if err := stream.Send(report); err != nil {
					if !errors.Is(err, io.EOF) {
						failures <- fmt.Errorf("send activity: %w", err)
					}
					return
				}
			}
		}
	}()
	defer stream.Close()
	for {
		response, err := stream.Receive()
		if err != nil {
			failures <- err
			return
		}
		select {
		case responses <- response:
		case <-ctx.Done():
			return
		}
	}
}

func gatewayControlRevoked(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated, connect.CodePermissionDenied, connect.CodeNotFound, connect.CodeInvalidArgument, connect.CodeFailedPrecondition:
		return true
	default:
		return false
	}
}

type runningGateway struct {
	cancel   context.CancelFunc
	http     *http.Server
	httpLn   net.Listener
	sshLn    net.Listener
	routes   *routeStore
	sessions *sessionRegistry
	health   *healthcheck.State
	done     chan struct{}
	stopOnce sync.Once
}

func startGateway(parent context.Context, output io.Writer, client componentv1connect.ComponentServiceClient, certificates *transport.FileCertificates, health *healthcheck.State, snapshot *componentv1.GatewayControlResponse) (*runningGateway, error) {
	config, err := componentpkg.GatewayConfigFromProto(snapshot.GetConfig())
	if err != nil {
		return nil, err
	}
	hostKey, err := os.ReadFile("/var/run/codespace/gateway/ssh-host-key")
	if err != nil {
		return nil, fmt.Errorf("read Gateway SSH host key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(hostKey)
	if err != nil {
		return nil, fmt.Errorf("parse Gateway SSH host key: %w", err)
	}
	sessionKey, err := os.ReadFile("/var/run/codespace/gateway/session-key")
	if err != nil {
		return nil, fmt.Errorf("read Gateway session key: %w", err)
	}
	sessions, err := newSessionRegistryFromConfig(config, sessionKey)
	if err != nil {
		return nil, fmt.Errorf("initialize Gateway sessions: %w", err)
	}
	sessions.requireWorkspaceAck = true
	origin, err := newOriginPolicy(config.HTTP.PublicURL)
	if err != nil {
		return nil, err
	}
	routes := newRouteStore(&agentBackend{Manager: client, Certificates: certificates})
	access := newAccessControllerFromConfig(config)
	control := &componentControlPlane{Client: client}
	sshServer, err := newSSHServer(signer, routes, routes, control, sessions, access, config)
	if err != nil {
		return nil, err
	}
	if err := routes.ReplaceSharedGatewayRuntimes(gatewayRuntimes(snapshot.Runtimes)); err != nil {
		return nil, err
	}
	httpServer := &http.Server{
		Handler:           gatewayClientIPMiddleware(newHandler(sessions, access, control, origin, newBrowserAuth(routes), routes), config.HTTP.TrustedProxyCIDRs),
		ReadHeaderTimeout: gatewayHTTPReadHeaderTime,
		MaxHeaderBytes:    gatewayHTTPMaxHeaderBytes,
	}
	httpLn, err := net.Listen("tcp", config.HTTP.Listen)
	if err != nil {
		routes.Close()
		return nil, err
	}
	sshLn, err := net.Listen("tcp", config.SSH.Listen)
	if err != nil {
		_ = httpLn.Close()
		routes.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	runtime := &runningGateway{cancel: cancel, http: httpServer, httpLn: httpLn, sshLn: sshLn, routes: routes, sessions: sessions, health: health, done: make(chan struct{})}
	go func() {
		defer close(runtime.done)
		errorsCh := make(chan error, 2)
		go func() {
			if err := httpServer.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				errorsCh <- err
			}
		}()
		go serveSSH(ctx, errorsCh, sshLn, sshServer)
		select {
		case <-ctx.Done():
		case <-errorsCh:
			health.Fail()
			cancel()
		}
	}()
	health.Ready()
	runtimeCount, routeCount := routes.Counts()
	gatewayLog(ctx, slog.LevelInfo, "gateway_started",
		slog.String("http_listen", httpLn.Addr().String()),
		slog.String("ssh_listen", sshLn.Addr().String()),
		slog.Int("runtime_count", runtimeCount),
		slog.Int("route_count", routeCount),
	)
	_, _ = fmt.Fprintf(output, "codespace gateway HTTP listening on %s\ncodespace gateway SSH listening on %s\n", httpLn.Addr(), sshLn.Addr())
	return runtime, nil
}

func (r *runningGateway) stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		r.health.NotReady()
		r.cancel()
		r.routes.Close()
		_ = r.httpLn.Close()
		_ = r.sshLn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.http.Shutdown(ctx)
		select {
		case <-r.done:
		case <-ctx.Done():
		}
	})
}

func gatewayRuntimes(routes []*componentv1.GatewayRuntimeRoute) []runtimeSnapshot {
	result := make([]runtimeSnapshot, 0, len(routes))
	for _, route := range routes {
		if route == nil || !validAgentAddress(route.AgentAddress) {
			continue
		}
		item := runtimeSnapshot{
			SiteUID: route.SiteUid, ResourceUID: route.ResourceUid, RuntimeKey: route.RuntimeKey,
			GiteaWebURL: route.GiteaWebUrl, PodUID: route.PodUid, AgentAddress: route.AgentAddress,
			TargetVersion: route.TargetVersion,
		}
		for _, endpoint := range route.Endpoints {
			if endpoint != nil {
				item.Endpoints = append(item.Endpoints, endpointSnapshot{EndpointID: endpoint.EndpointId, Label: endpoint.Label, Public: endpoint.Public})
			}
		}
		result = append(result, item)
	}
	return result
}
