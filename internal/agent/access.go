// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package agent owns the Runtime Pod lifecycle, durable execution journal, and
// authenticated data plane exposed to Gateway.
package agent

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"gitea.dev/codespace/devcontainer"
	containerdocker "gitea.dev/codespace/devcontainer/docker"
	"gitea.dev/codespace/internal/accessticket"
	"gitea.dev/codespace/internal/devcontainerruntime"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"gitea.dev/codespace/internal/rpc/agent/v1/agentv1connect"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// AccessServer exposes only the current Dev Container target. Kubernetes and
// lifecycle operations remain outside this service.
type AccessServer struct {
	agentv1connect.UnimplementedAgentAccessServiceHandler
	Runtime  *Runtime
	sessions chan struct{}
}

func NewAccessServer(runtime *Runtime) *AccessServer {
	return &AccessServer{Runtime: runtime, sessions: make(chan struct{}, 64)}
}

func (s *AccessServer) Handler() (string, http.Handler) {
	rpcServer := connect.NewServer()
	agentv1connect.RegisterAgentAccessServiceHandler(rpcServer, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpcServer, connecthttp.WithReadMaxBytes(256*1024), connecthttp.WithSendMaxBytes(256*1024))
	return "/" + agentv1connect.AgentAccessServiceName + "/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		stopClose := context.AfterFunc(ctx, func() { _ = r.Body.Close() })
		defer stopClose()
		defer func() {
			cancel()
			_ = r.Body.Close()
		}()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *AccessServer) Access(ctx context.Context, stream agentv1connect.AgentAccessServiceAccessServerStream) error {
	select {
	case s.sessions <- struct{}{}:
		defer func() { <-s.sessions }()
	default:
		return connect.NewError(connect.CodeResourceExhausted, "agent access session limit reached")
	}
	request, err := stream.Receive()
	if err != nil {
		return err
	}
	open := request.GetOpen()
	if open == nil || open.Ticket == "" {
		return connect.NewError(connect.CodeInvalidArgument, "first access frame must open one capability")
	}
	runtime := s.Runtime
	access, err := runtime.authorize(open)
	if err != nil {
		return connect.NewError(connect.CodePermissionDenied, err.Error()).WithCause(err)
	}
	if access.isExec() {
		return runtime.runAccessExec(ctx, stream, access, open)
	}
	ctx, cancel, err := runtime.networkAccessContext(ctx, access.target)
	if err != nil {
		return err
	}
	defer cancel()
	switch access.capability {
	case agentv1.AccessCapability_ACCESS_CAPABILITY_ENDPOINT:
		return runtime.connectTCP(ctx, access.target, access.endpoint.ContainerId, access.endpoint.Port, stream)
	case agentv1.AccessCapability_ACCESS_CAPABILITY_LOOPBACK_TCP:
		return runtime.connectTCP(ctx, access.target, access.target.PrimaryContainerId, open.GetTcp().GetPort(), stream)
	case agentv1.AccessCapability_ACCESS_CAPABILITY_REVERSE_TCP_LISTEN:
		return runtime.listenReverse(ctx, access.target, open.GetReverseTcpListen(), stream)
	case agentv1.AccessCapability_ACCESS_CAPABILITY_REVERSE_TCP_ACCEPT:
		request := open.GetReverseTcpAccept()
		connection, err := runtime.forwards.accept(request.GetListenerId(), request.GetConnectionId())
		if err != nil {
			return err
		}
		return bridgeTCPConnection(ctx, stream, connection)
	default:
		return connect.NewError(connect.CodeInvalidArgument, "access capability is invalid")
	}
}

func (r *Runtime) matchesTargetLocked(containerID string, version int64) bool {
	return r.target != nil && r.target.PrimaryContainerId == containerID && r.target.Version == version
}

// Network streams and postAttach commands end with either the caller or the
// workspace. Publishing another port only changes tickets for new requests.
func (r *Runtime) accessContextLocked(ctx context.Context, containerID string, version int64) (context.Context, context.CancelFunc, error) {
	if !r.matchesTargetLocked(containerID, version) {
		return nil, nil, connect.NewError(connect.CodeFailedPrecondition, "runtime access target changed")
	}
	if r.accessCtx == nil {
		r.accessCtx, r.cancelAccess = context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(r.accessCtx, cancel)
	return ctx, func() { stop(); cancel() }, nil
}

func (r *Runtime) networkAccessContext(ctx context.Context, target *agentv1.AccessTarget) (context.Context, context.CancelFunc, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.accessContextLocked(ctx, target.PrimaryContainerId, target.Version)
}

func (r *Runtime) setAccessState(target *agentv1.AccessTarget, secrets map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if target == nil || !r.matchesTargetLocked(target.PrimaryContainerId, target.Version) {
		if r.cancelAccess != nil {
			r.cancelAccess()
			r.accessCtx, r.cancelAccess = nil, nil
		}
		r.forwards.close()
	}
	r.target = proto.CloneOf(target)
	r.secrets = maps.Clone(secrets)
}

func (r *Runtime) closeAccess() {
	r.setAccessState(nil, nil)
	r.postAttachTasks.Wait()
}

// authorizedAccess keeps the verified capability and its target together. Only
// process requests need the workspace secrets in their environment.
type authorizedAccess struct {
	capability agentv1.AccessCapability
	target     *agentv1.AccessTarget
	endpoint   *agentv1.EndpointTarget
	state      *devcontainer.State
	secrets    map[string]string
}

func (a *authorizedAccess) isExec() bool {
	switch a.capability {
	case agentv1.AccessCapability_ACCESS_CAPABILITY_SHELL, agentv1.AccessCapability_ACCESS_CAPABILITY_COMMAND, agentv1.AccessCapability_ACCESS_CAPABILITY_SFTP:
		return true
	default:
		return false
	}
}

func (r *Runtime) authorize(open *agentv1.OpenAccess) (*authorizedAccess, error) {
	capability := accessCapability(open)
	if capability == agentv1.AccessCapability_ACCESS_CAPABILITY_UNSPECIFIED {
		return nil, fmt.Errorf("access capability is invalid")
	}
	r.mu.RLock()
	target := proto.CloneOf(r.target)
	access := &authorizedAccess{capability: capability, target: target}
	if access.isExec() {
		access.secrets = maps.Clone(r.secrets)
	}
	verificationKey := append([]byte(nil), r.verificationKey...)
	r.mu.RUnlock()
	if target == nil {
		return nil, fmt.Errorf("runtime access target is not ready")
	}
	claims, err := accessticket.Verify(ed25519.PublicKey(verificationKey), open.Ticket, time.Now())
	if err != nil {
		return nil, err
	}
	identity := r.Journal.record.Identity
	if claims.SiteUid != identity.SiteUID || claims.ResourceUid != identity.ResourceUID || claims.CodespaceId != identity.CodespaceID || claims.PodUid != r.PodUID || claims.TargetVersion != target.Version || claims.Capability != capability {
		return nil, fmt.Errorf("access ticket does not match the current runtime target")
	}
	if capability == agentv1.AccessCapability_ACCESS_CAPABILITY_ENDPOINT {
		requested := open.GetEndpoint()
		if requested == nil || requested.EndpointId != claims.EndpointId {
			return nil, fmt.Errorf("endpoint access does not match its ticket")
		}
		for _, item := range target.Endpoints {
			if item.GetEndpoint().GetEndpointId() == requested.EndpointId {
				access.endpoint = item
				break
			}
		}
		if access.endpoint == nil {
			return nil, fmt.Errorf("endpoint is not in the current target")
		}
	}
	state, err := r.Journal.readEnvironment()
	if err != nil || state.PrimaryContainerID != target.PrimaryContainerId {
		return nil, fmt.Errorf("saved Dev Container does not match the access target")
	}
	access.state = state
	return access, nil
}

func accessCapability(open *agentv1.OpenAccess) agentv1.AccessCapability {
	switch open.Capability.(type) {
	case *agentv1.OpenAccess_Shell:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_SHELL
	case *agentv1.OpenAccess_Command:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_COMMAND
	case *agentv1.OpenAccess_Sftp:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_SFTP
	case *agentv1.OpenAccess_Endpoint:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_ENDPOINT
	case *agentv1.OpenAccess_Tcp:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_LOOPBACK_TCP
	case *agentv1.OpenAccess_ReverseTcpListen:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_REVERSE_TCP_LISTEN
	case *agentv1.OpenAccess_ReverseTcpAccept:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_REVERSE_TCP_ACCEPT
	default:
		return agentv1.AccessCapability_ACCESS_CAPABILITY_UNSPECIFIED
	}
}

func (a *authorizedAccess) execOptions(ctx context.Context, open *agentv1.OpenAccess) (client.ExecCreateOptions, error) {
	state := a.state
	var command []string
	var terminal *agentv1.Terminal
	commandValue := ""
	switch a.capability {
	case agentv1.AccessCapability_ACCESS_CAPABILITY_SHELL:
		requestedShell := open.GetShell()
		if requestedShell == nil {
			return client.ExecCreateOptions{}, connect.NewError(connect.CodeInvalidArgument, "shell request is invalid")
		}
		terminal = requestedShell.Terminal
	case agentv1.AccessCapability_ACCESS_CAPABILITY_COMMAND:
		requestedCommand := open.GetCommand()
		if requestedCommand == nil {
			return client.ExecCreateOptions{}, connect.NewError(connect.CodeInvalidArgument, "command is invalid")
		}
		commandValue = requestedCommand.GetCommand()
		if commandValue == "" || len(commandValue) > 32*1024 || strings.ContainsRune(commandValue, 0) {
			return client.ExecCreateOptions{}, connect.NewError(connect.CodeInvalidArgument, "command is invalid")
		}
		terminal = requestedCommand.Terminal
	case agentv1.AccessCapability_ACCESS_CAPABILITY_SFTP:
		command = []string{devcontainerruntime.ContainerRuntimeBinary, "runtime", "sftp", "--workdir", state.RemoteWorkdir}
	default:
		return client.ExecCreateOptions{}, connect.NewError(connect.CodeInvalidArgument, "access capability is invalid")
	}
	if terminal != nil {
		if terminal.Term == "" || len(terminal.Term) > 64 || strings.ContainsFunc(terminal.Term, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
			return client.ExecCreateOptions{}, connect.NewError(connect.CodeInvalidArgument, "terminal type is invalid")
		}
	}
	if a.capability != agentv1.AccessCapability_ACCESS_CAPABILITY_SFTP {
		engine, err := containerdocker.New(ctx, io.Discard, io.Discard)
		if err != nil {
			return client.ExecCreateOptions{}, err
		}
		loginShell, err := engine.ResolveRemoteUserShell(ctx, state)
		if err = errors.Join(err, engine.Close()); err != nil {
			return client.ExecCreateOptions{}, err
		}
		if a.capability == agentv1.AccessCapability_ACCESS_CAPABILITY_SHELL {
			command = []string{loginShell, "-l"}
		} else {
			command = []string{loginShell, "-c", commandValue}
		}
	}
	values := devcontainer.ProcessEnvironment(state.RemoteEnvironment, a.secrets)
	if terminal != nil {
		values["TERM"] = terminal.Term
		values["COLORTERM"] = "truecolor"
	}
	options := client.ExecCreateOptions{
		User: state.RemoteUser, WorkingDir: state.RemoteWorkdir,
		Env: devcontainer.EnvironmentList(values), Cmd: command,
		AttachStdin: true, AttachStdout: true, AttachStderr: true, TTY: terminal != nil,
	}
	if terminal != nil && terminal.Size != nil && terminal.Size.Columns > 0 && terminal.Size.Rows > 0 {
		options.ConsoleSize = client.ConsoleSize{Height: uint(terminal.Size.Rows), Width: uint(terminal.Size.Columns)}
	}
	return options, nil
}

func (r *Runtime) runAccessExec(ctx context.Context, stream agentv1connect.AgentAccessServiceAccessServerStream, access *authorizedAccess, open *agentv1.OpenAccess) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	options, err := access.execOptions(ctx, open)
	if err != nil {
		return err
	}
	apiClient, err := client.New(client.WithHost(DockerHost))
	if err != nil {
		return err
	}
	defer func() { _ = apiClient.Close() }()
	created, err := apiClient.ExecCreate(ctx, access.state.PrimaryContainerID, options)
	if err != nil {
		return err
	}
	attached, err := apiClient.ExecAttach(ctx, created.ID, client.ExecAttachOptions{TTY: options.TTY, ConsoleSize: options.ConsoleSize})
	if err != nil {
		return err
	}
	defer attached.Close()
	stopClose := context.AfterFunc(ctx, attached.Close)
	defer stopClose()
	if err := stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_Accepted{Accepted: true}}); err != nil {
		return err
	}
	r.startPostAttach(ctx, access.state, access.secrets, access.target.Version)
	inputErr := make(chan error, 1)
	go func() {
		err := receiveAccessInput(ctx, stream, apiClient, created.ID, &attached, options.TTY)
		inputErr <- err
		if !errors.Is(err, io.EOF) {
			cancel()
		}
	}()
	if err := sendAccessOutput(stream, attached.Reader, options.TTY); err != nil {
		return err
	}
	exitCode, waitErr := containerdocker.WaitExec(ctx, apiClient, created.ID)
	if waitErr == nil {
		waitErr = stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_ExitStatus{ExitStatus: int32(exitCode)}})
	}
	select {
	case receiveErr := <-inputErr:
		if !errors.Is(receiveErr, io.EOF) && !errors.Is(receiveErr, context.Canceled) {
			return errors.Join(waitErr, receiveErr)
		}
	default:
	}
	return waitErr
}

func (r *Runtime) startPostAttach(ctx context.Context, state *devcontainer.State, secrets map[string]string, version int64) {
	if len(state.LifecycleCommands.PostAttach) == 0 {
		return
	}
	r.mu.Lock()
	ctx, cancel, err := r.accessContextLocked(ctx, state.PrimaryContainerID, version)
	if err != nil {
		r.mu.Unlock()
		return
	}
	lifecycleDone := r.lifecycleDone
	r.postAttachTasks.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.postAttachTasks.Done()
		defer cancel()
		if lifecycleDone != nil {
			select {
			case <-ctx.Done():
				return
			case <-lifecycleDone:
			}
		}
		engine, err := containerdocker.New(ctx, io.Discard, io.Discard)
		if err == nil {
			err = errors.Join(engine.RunPostAttach(ctx, state, secrets), engine.Close())
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("Dev Container postAttachCommand failed", "operation", version, "error", err)
		}
	}()
}

func receiveAccessInput(ctx context.Context, stream agentv1connect.AgentAccessServiceAccessServerStream, apiClient *client.Client, execID string, attached *client.ExecAttachResult, tty bool) error {
	for {
		frame, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) && ctx.Err() == nil {
				_ = attached.CloseWrite()
			} else {
				attached.Close()
			}
			return err
		}
		switch value := frame.Frame.(type) {
		case *agentv1.AccessRequest_Stdin:
			_, err = attached.Conn.Write(value.Stdin)
		case *agentv1.AccessRequest_Resize:
			if !tty || value.Resize == nil || value.Resize.Columns == 0 || value.Resize.Rows == 0 {
				err = fmt.Errorf("terminal resize is invalid")
			} else {
				_, err = apiClient.ExecResize(ctx, execID, client.ExecResizeOptions{Height: uint(value.Resize.Rows), Width: uint(value.Resize.Columns)})
			}
		case *agentv1.AccessRequest_Signal:
			if value.Signal <= 0 || value.Signal > 64 {
				err = fmt.Errorf("process signal is invalid")
			} else if inspect, inspectErr := apiClient.ExecInspect(ctx, execID, client.ExecInspectOptions{}); inspectErr != nil || inspect.PID <= 0 {
				err = errors.Join(inspectErr, fmt.Errorf("workspace process is not running"))
			} else {
				err = unix.Kill(inspect.PID, syscall.Signal(value.Signal))
			}
		case *agentv1.AccessRequest_StdinEof:
			switch {
			case !value.StdinEof:
				err = fmt.Errorf("stdin EOF frame is invalid")
			case tty:
				// A PTY receives terminal EOF as EOT. Let the process finish
				// before closing the hijacked input so pending output is kept.
				_, _ = attached.Conn.Write([]byte{0x04})
				deadline := time.Now().Add(time.Second)
				for time.Now().Before(deadline) {
					inspect, inspectErr := apiClient.ExecInspect(ctx, execID, client.ExecInspectOptions{})
					if inspectErr != nil || !inspect.Running {
						break
					}
					select {
					case <-ctx.Done():
						err = ctx.Err()
					case <-time.After(10 * time.Millisecond):
					}
					if err != nil {
						break
					}
				}
				if err == nil {
					err = attached.CloseWrite()
				}
			default:
				err = attached.CloseWrite()
			}
		default:
			err = fmt.Errorf("access frame is invalid after open")
		}
		if err != nil {
			attached.Close()
			return err
		}
	}
}

func sendAccessOutput(stream agentv1connect.AgentAccessServiceAccessServerStream, reader io.Reader, tty bool) error {
	if tty {
		return copyFrames(reader, func(value []byte) error {
			return stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_Stdout{Stdout: value}})
		})
	}
	stdout := frameWriter{send: func(value []byte) error {
		return stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_Stdout{Stdout: value}})
	}}
	stderr := frameWriter{send: func(value []byte) error {
		return stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_Stderr{Stderr: value}})
	}}
	_, err := stdcopy.StdCopy(stdout, stderr, reader)
	return err
}

type frameWriter struct{ send func([]byte) error }

func (w frameWriter) Write(value []byte) (int, error) {
	if err := w.send(append([]byte(nil), value...)); err != nil {
		return 0, err
	}
	return len(value), nil
}

func copyFrames(reader io.Reader, send func([]byte) error) error {
	buffer := make([]byte, 32*1024)
	for {
		read, err := reader.Read(buffer)
		if read > 0 {
			if sendErr := send(append([]byte(nil), buffer[:read]...)); sendErr != nil {
				return sendErr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
