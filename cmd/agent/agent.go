// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package agent defines the internal Runtime Pod process.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	agentpkg "gitea.dev/codespace/internal/agent"
	"gitea.dev/codespace/internal/cgroup"
	"gitea.dev/codespace/internal/devcontainerruntime"
	identitypkg "gitea.dev/codespace/internal/identity"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"gitea.dev/codespace/internal/rpc/agent/v1/agentv1connect"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"gitea.dev/codespace/internal/runtimeplatform"
	"gitea.dev/codespace/internal/transport"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

// NewCommand creates the internal Runtime Pod Agent command.
func NewCommand() *cobra.Command {
	var worker bool
	command := &cobra.Command{
		Use:    "agent",
		Short:  "Run the Codespace Runtime Pod agent",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(command *cobra.Command, _ []string) error {
			if os.Getpid() == 1 && !worker {
				return agentpkg.Supervise(command.Context(), os.Args[0], []string{"agent", "--worker"}, os.Stdin, os.Stdout, os.Stderr)
			}
			if !worker {
				return fmt.Errorf("agent worker must be started by the PID 1 supervisor")
			}
			return runWorker(command.Context(), command.ErrOrStderr())
		},
	}
	command.Flags().BoolVar(&worker, "worker", false, "run the supervised Agent worker")
	_ = command.Flags().MarkHidden("worker")
	return command
}

func runWorker(parent context.Context, diagnostics io.Writer) (returnErr error) {
	managerURL := strings.TrimSpace(os.Getenv("CODESPACE_MANAGER_URL"))
	endpoint, err := url.Parse(managerURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return fmt.Errorf("CODESPACE_MANAGER_URL must be an HTTPS origin")
	}
	codespaceID, err := strconv.ParseInt(os.Getenv("CODESPACE_ID"), 10, 64)
	if err != nil || codespaceID <= 0 {
		return fmt.Errorf("CODESPACE_ID must be positive")
	}
	identity := agentpkg.VolumeIdentity{
		SiteUID: strings.TrimSpace(os.Getenv("CODESPACE_SITE_UID")), ResourceUID: strings.TrimSpace(os.Getenv("CODESPACE_RESOURCE_UID")), CodespaceID: codespaceID,
	}
	podUID := strings.TrimSpace(os.Getenv("CODESPACE_POD_UID"))
	if podUID == "" {
		return fmt.Errorf("CODESPACE_POD_UID is required")
	}
	var devContainer devcontainerruntime.Configuration
	if err := json.Unmarshal([]byte(os.Getenv("CODESPACE_DEVCONTAINER_CONFIGURATION")), &devContainer); err != nil {
		return fmt.Errorf("decode CODESPACE_DEVCONTAINER_CONFIGURATION: %w", err)
	}
	if err := devContainer.Validate(); err != nil {
		return fmt.Errorf("CODESPACE_DEVCONTAINER_CONFIGURATION: %w", err)
	}
	var nativeConfiguration *runtimeplatform.NativeConfiguration
	if err := json.Unmarshal([]byte(os.Getenv("CODESPACE_NATIVE_CONFIGURATION")), &nativeConfiguration); err != nil {
		return fmt.Errorf("decode CODESPACE_NATIVE_CONFIGURATION: %w", err)
	}
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	managerIdentity := strings.TrimSpace(os.Getenv("CODESPACE_MANAGER_IDENTITY"))
	if _, err := identitypkg.ParseManagerURI(managerIdentity); err != nil {
		return fmt.Errorf("CODESPACE_MANAGER_IDENTITY: %w", err)
	}
	certificates, err := transport.NewFileCertificates("/run/identity")
	if err != nil {
		return err
	}
	tlsConfig, err := certificates.Client(func(identity *url.URL) error {
		if identity.String() != managerIdentity {
			return fmt.Errorf("manager identity does not match this Codespace installation")
		}
		return nil
	})
	if err != nil {
		return err
	}
	httpClient := &http.Client{Transport: &http.Transport{
		TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
	}}
	defer httpClient.CloseIdleConnections()
	remote := agentv1connect.NewAgentControlServiceClient(connect.NewClient(connecthttp.NewTransport(httpClient, strings.TrimRight(managerURL, "/"), connecthttp.WithGRPC())))
	if device := strings.TrimSpace(os.Getenv("CODESPACE_DATA_DEVICE")); device != "" {
		unmount, err := agentpkg.MountDataVolume(ctx, device, "/var/lib/codespace", func(ctx context.Context, initialized bool) error {
			attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, err := remote.PrepareVolume(attempt, &agentv1.PrepareVolumeRequest{Initialized: initialized})
			return err
		})
		if err != nil {
			return err
		}
		defer func() { returnErr = errors.Join(returnErr, unmount()) }()
	}
	journal, err := agentpkg.OpenJournal("/var/lib/codespace", identity)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, journal.Close()) }()
	if err := os.MkdirAll(filepath.Dir(strings.TrimPrefix(agentpkg.DockerHost, "unix://")), 0o700); err != nil {
		return err
	}
	if err := os.Setenv("DOCKER_HOST", agentpkg.DockerHost); err != nil {
		return err
	}
	usbIP, err := agentpkg.PrepareUSBIP(strings.TrimSpace(os.Getenv("CODESPACE_RUNTIME_ISOLATION")) == "kata")
	if err != nil {
		return fmt.Errorf("prepare Kata USB/IP: %w", err)
	}
	_, hierarchy, err := cgroup.Discover()
	if err != nil {
		slog.Warn("Discover Runtime cgroup", "error", err)
	}
	runtime := &agentpkg.Runtime{Debug: os.Getenv("CODESPACE_DEBUG") == "true", Isolation: os.Getenv("CODESPACE_RUNTIME_ISOLATION"), Cgroup: hierarchy, Journal: journal, PodUID: podUID, DockerDirectory: "/var/lib/codespace", Diagnostics: diagnostics, DevContainer: devContainer, NativeConfiguration: nativeConfiguration, USBIP: usbIP}
	runtime.ConnectionEnvironment = make(map[string]string, len(runtimeplatform.ConnectionEnvironmentNames))
	for _, name := range runtimeplatform.ConnectionEnvironmentNames {
		runtime.ConnectionEnvironment[name] = os.Getenv(name)
	}
	defer func() { returnErr = errors.Join(returnErr, runtime.Close()) }()
	runtimeListener, runtimeServer, err := prepareRuntimeServer(ctx, runtime, remote)
	if err != nil {
		return err
	}
	defer func() {
		_ = runtimeListener.Close()
		_ = os.Remove(runtimeendpoint.AgentSocketPath)
	}()
	sampler := agentpkg.NewResourceSampler(hierarchy)
	client := &agentpkg.ControlClient{Journal: journal, Remote: remote, Execute: runtime.Execute, Sample: sampler.Sample, TargetChanges: runtime.TargetChanges(), CurrentTarget: runtime.CurrentAccessTarget}
	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error { return runAccessServer(groupCtx, runtime, certificates) })
	group.Go(func() error { return serveRuntimeServer(groupCtx, runtimeListener, runtimeServer) })
	group.Go(func() error { return client.Run(groupCtx) })
	group.Go(func() error { return runtime.MonitorDocker(groupCtx) })
	group.Go(func() error {
		if err := runtime.USBIP.WatchDeviceChanges(groupCtx); err != nil {
			slog.Warn("USB device change notifications stopped", "error", err)
		}
		return nil
	})
	err = group.Wait()
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func prepareRuntimeServer(ctx context.Context, runtime *agentpkg.Runtime, remote agentv1connect.AgentControlServiceClient) (net.Listener, *http.Server, error) {
	if err := os.MkdirAll(filepath.Dir(runtimeendpoint.AgentSocketPath), 0o755); err != nil {
		return nil, nil, err
	}
	if info, err := os.Lstat(runtimeendpoint.AgentSocketPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, nil, fmt.Errorf("runtime command socket path is occupied by a non-socket")
		}
		if err := os.Remove(runtimeendpoint.AgentSocketPath); err != nil {
			return nil, nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", runtimeendpoint.AgentSocketPath)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(runtimeendpoint.AgentSocketPath, 0o666); err != nil {
		_ = listener.Close()
		_ = os.Remove(runtimeendpoint.AgentSocketPath)
		return nil, nil, err
	}
	rpcServer := connect.NewServer()
	agentv1connect.RegisterRuntimeEndpointServiceHandler(rpcServer, &agentpkg.RuntimeEndpointServer{Runtime: runtime})
	agentv1connect.RegisterRuntimeUSBIPServiceHandler(rpcServer, &agentpkg.RuntimeUSBIPServer{Runtime: runtime})
	events := &agentpkg.RuntimeEventServer{Runtime: runtime, Remote: remote}
	agentv1connect.RegisterRuntimeEventServiceHandler(rpcServer, events)
	runtime.USBIP.ReportEvent = func(ctx context.Context, message string) {
		if _, err := events.Emit(ctx, &agentv1.EmitRequest{Type: "usb", Message: message}); err != nil {
			slog.Warn("Report USB event", "error", err)
		}
	}
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpcServer, connecthttp.WithReadMaxBytes(128*1024))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 * 1024}
	return listener, server, nil
}

func serveRuntimeServer(ctx context.Context, listener net.Listener, server *http.Server) error {
	server.BaseContext = func(net.Listener) context.Context { return ctx }
	stop := context.AfterFunc(ctx, func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	})
	defer stop()
	err := server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func runAccessServer(ctx context.Context, runtime *agentpkg.Runtime, certificates *transport.FileCertificates) error {
	tlsConfig, err := certificates.Server(func(identity *url.URL) error {
		component, err := identitypkg.ParseComponentURI(identity)
		if err != nil || component.Role != "gateway" {
			return fmt.Errorf("gateway identity is invalid")
		}
		return nil
	})
	if err != nil {
		return err
	}
	path, handler := agentpkg.NewAccessServer(runtime).Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := &http.Server{Handler: mux, TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Minute, MaxHeaderBytes: 32 * 1024}
	address := strings.TrimSpace(os.Getenv("CODESPACE_AGENT_ACCESS_ADDRESS"))
	if address == "" {
		address = ":8444"
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	server.BaseContext = func(net.Listener) context.Context { return ctx }
	stop := context.AfterFunc(ctx, func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	})
	defer stop()
	err = server.ServeTLS(listener, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
