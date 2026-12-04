// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"golang.org/x/sync/errgroup"

	"gitea.dev/codespace/devcontainer"
)

//go:embed builtin/resolve-user-shell.sh
var resolveUserShellScript string

type lifecycleCommand struct {
	name      string
	arguments []string
}

func runInitializeCommand(ctx context.Context, command devcontainer.Command, user devcontainer.HostUser, workdir string, environment map[string]string, stdout, stderr io.Writer) error {
	commands, err := decodeCommand("initializeCommand", command)
	if err != nil || len(commands) == 0 {
		return err
	}
	group, groupCtx := errgroup.WithContext(ctx)
	for _, command := range commands {
		_, _ = fmt.Fprintf(stdout, "[INFO] [lifecycle] Running %s in the runtime workspace\n", command.name)
		group.Go(func() error {
			arguments := command.arguments
			process := exec.CommandContext(groupCtx, arguments[0], arguments[1:]...)
			process.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			process.Cancel = func() error {
				if err := syscall.Kill(-process.Process.Pid, syscall.SIGKILL); err != nil {
					if errors.Is(err, syscall.ESRCH) {
						return os.ErrProcessDone
					}
					return err
				}
				return nil
			}
			process.WaitDelay = 2 * time.Second
			process.Dir = workdir
			process.Stdout = stdout
			process.Stderr = stderr
			values := map[string]string{"PATH": os.Getenv("PATH")}
			maps.Copy(values, environment)
			if strings.TrimSpace(user.Name) != "" {
				values["USER"] = user.Name
				values["LOGNAME"] = user.Name
			}
			if strings.TrimSpace(user.Home) != "" {
				values["HOME"] = user.Home
			}
			process.Env = devcontainer.EnvironmentList(values)
			if user.UID != uint32(os.Geteuid()) || user.GID != uint32(os.Getegid()) {
				if os.Geteuid() != 0 {
					return fmt.Errorf("command %q requires host user %d:%d, current process is %d:%d", arguments[0], user.UID, user.GID, os.Geteuid(), os.Getegid())
				}
				process.SysProcAttr.Credential = &syscall.Credential{Uid: user.UID, Gid: user.GID}
			}
			if err := process.Run(); err != nil {
				return fmt.Errorf("run %s: %w", command.name, errors.Join(err, groupCtx.Err()))
			}
			return nil
		})
	}
	return group.Wait()
}

func decodeCommand(stage string, command devcontainer.Command) ([]lifecycleCommand, error) {
	if len(command.Value) == 0 || bytes.Equal(bytes.TrimSpace(command.Value), []byte("null")) {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal(command.Value, &value); err != nil {
		return nil, err
	}
	toArguments := func(value any) ([]string, error) {
		switch value := value.(type) {
		case string:
			return []string{"/bin/sh", "-c", value}, nil
		case []any:
			arguments := make([]string, len(value))
			for i, item := range value {
				arguments[i], _ = item.(string)
			}
			if len(arguments) == 0 || strings.TrimSpace(arguments[0]) == "" {
				return nil, fmt.Errorf("lifecycle command is empty")
			}
			return arguments, nil
		default:
			return nil, fmt.Errorf("lifecycle command has an invalid value")
		}
	}
	if object, ok := value.(map[string]any); ok {
		result := make([]lifecycleCommand, 0, len(object))
		for _, name := range slices.Sorted(maps.Keys(object)) {
			arguments, err := toArguments(object[name])
			if err != nil {
				return nil, fmt.Errorf("lifecycle command %s: %w", name, err)
			}
			result = append(result, lifecycleCommand{name: stage + "." + name, arguments: arguments})
		}
		return result, nil
	}
	arguments, err := toArguments(value)
	if err != nil {
		return nil, err
	}
	return []lifecycleCommand{{name: stage, arguments: arguments}}, nil
}

func (e *Engine) executeLifecycleCommand(ctx context.Context, environment *devcontainer.State, name string, command devcontainer.Command, secrets map[string]string) error {
	commands, err := decodeCommand(name, command)
	if err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	if len(commands) == 0 {
		return nil
	}
	group, groupCtx := errgroup.WithContext(ctx)
	for _, command := range commands {
		_, _ = fmt.Fprintf(e.stdout, "[INFO] [lifecycle] Running %s in the Dev Container\n", command.name)
		group.Go(func() error {
			environmentValues := devcontainer.ProcessEnvironment(environment.RemoteEnvironment, secrets)
			if err := e.Run(groupCtx, environment.PrimaryContainerID, environment.RemoteUser, environment.RemoteWorkdir, command.arguments, environmentValues, nil); err != nil {
				return fmt.Errorf("run %s: %w", command.name, err)
			}
			return nil
		})
	}
	return group.Wait()
}

func runLifecycleStage(ctx context.Context, runner RunLifecycleFunc, stage devcontainer.LifecycleStage, command devcontainer.Command, run func(context.Context) error) error {
	if len(command.Value) == 0 {
		return nil
	}
	if runner == nil {
		return run(ctx)
	}
	return runner(ctx, stage, run)
}

func (e *Engine) executeLifecycleStage(ctx context.Context, environment *devcontainer.State, stage devcontainer.LifecycleStage, commands []devcontainer.Command, secrets map[string]string, runner RunLifecycleFunc) error {
	if len(commands) == 0 {
		return nil
	}
	run := func(ctx context.Context) error {
		for _, command := range commands {
			if err := e.executeLifecycleCommand(ctx, environment, string(stage), command, secrets); err != nil {
				return err
			}
		}
		return nil
	}
	if runner != nil {
		return runner(ctx, stage, run)
	}
	return run(ctx)
}

// RunPostAttach runs postAttachCommand for a new user attachment.
func (e *Engine) RunPostAttach(ctx context.Context, environment *devcontainer.State, secrets map[string]string) error {
	return e.executeLifecycleStage(ctx, environment, devcontainer.LifecycleStagePostAttach, environment.LifecycleCommands.PostAttach, secrets, nil)
}

// Run streams a command's output without retaining it in memory.
func (e *Engine) Run(ctx context.Context, containerID, user, workdir string, command []string, environment map[string]string, stdin io.Reader) error {
	_, _, err := e.exec(ctx, containerID, user, workdir, command, environment, stdin, e.stdout, e.stderr, false)
	return err
}

// RunDetached starts a long-running command without attaching its streams to
// the lifecycle operation that launched it.
func (e *Engine) RunDetached(ctx context.Context, containerID, user, workdir string, command []string, environment map[string]string) error {
	created, err := e.client.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User: user, WorkingDir: workdir, Cmd: command, Env: devcontainer.EnvironmentList(environment),
	})
	if err != nil {
		return fmt.Errorf("create detached container exec: %w", err)
	}
	if _, err := e.client.ExecStart(ctx, created.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return fmt.Errorf("start detached container exec: %w", err)
	}
	return nil
}

const maxExecCaptureBytes = 1024 * 1024

type execOutput struct {
	stream  io.Writer
	capture bool
	buffer  bytes.Buffer
	last    byte
	written bool
}

func (o *execOutput) Write(data []byte) (int, error) {
	if o.capture {
		if len(data) > maxExecCaptureBytes-o.buffer.Len() {
			return 0, fmt.Errorf("container command output exceeds %d bytes", maxExecCaptureBytes)
		}
		_, _ = o.buffer.Write(data)
	}
	n, err := o.stream.Write(data)
	if n > 0 {
		o.last, o.written = data[n-1], true
	}
	return n, err
}

func (e *Engine) exec(ctx context.Context, containerID, user, workdir string, command []string, environment map[string]string, stdin io.Reader, streamStdout, streamStderr io.Writer, capture bool) ([]byte, []byte, error) {
	created, err := e.client.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         user,
		WorkingDir:   workdir,
		Cmd:          command,
		Env:          devcontainer.EnvironmentList(environment),
		AttachStdin:  stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create container exec: %w", err)
	}
	attached, err := e.client.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("attach container exec: %w", err)
	}
	defer attached.Close()
	stopClose := context.AfterFunc(ctx, attached.Close)
	defer stopClose()
	if stdin != nil {
		if closer, ok := stdin.(io.ReadCloser); ok {
			stopInput := context.AfterFunc(ctx, func() { _ = closer.Close() })
			defer stopInput()
			defer func() { _ = closer.Close() }()
		}
		go func() {
			_, _ = io.Copy(attached.Conn, stdin)
			_ = attached.CloseWrite()
		}()
	}
	stdout := execOutput{stream: streamStdout, capture: capture}
	stderr := execOutput{stream: streamStderr, capture: capture}
	if _, err := stdcopy.StdCopy(&stdout, &stderr, attached.Reader); err != nil {
		return stdout.buffer.Bytes(), stderr.buffer.Bytes(), fmt.Errorf("read container exec output: %w", errors.Join(err, ctx.Err()))
	}
	if stdout.written && stdout.last != '\n' {
		if _, err := fmt.Fprintln(streamStdout); err != nil {
			return stdout.buffer.Bytes(), stderr.buffer.Bytes(), fmt.Errorf("terminate container stdout log line: %w", err)
		}
	}
	if stderr.written && stderr.last != '\n' {
		if _, err := fmt.Fprintln(streamStderr); err != nil {
			return stdout.buffer.Bytes(), stderr.buffer.Bytes(), fmt.Errorf("terminate container stderr log line: %w", err)
		}
	}
	exitCode, err := WaitExec(ctx, e.client, created.ID)
	if err != nil {
		return stdout.buffer.Bytes(), stderr.buffer.Bytes(), err
	}
	if exitCode != 0 {
		return stdout.buffer.Bytes(), stderr.buffer.Bytes(), fmt.Errorf("container command exited with status %d", exitCode)
	}
	return stdout.buffer.Bytes(), stderr.buffer.Bytes(), nil
}

// WaitExec returns the final exit code. Closing stdout and stderr does not
// necessarily mean the command has exited.
func WaitExec(ctx context.Context, api client.APIClient, execID string) (int, error) {
	for {
		result, err := api.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			return 0, fmt.Errorf("inspect container exec: %w", err)
		}
		if !result.Running {
			return result.ExitCode, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// CopyContent copies in-memory content into a container with the requested mode.
func (e *Engine) CopyContent(ctx context.Context, containerID, target string, mode int64, content []byte) error {
	var buffer bytes.Buffer
	archive := tar.NewWriter(&buffer)
	if err := archive.WriteHeader(&tar.Header{Name: filepath.Base(target), Mode: mode, Size: int64(len(content))}); err != nil {
		return fmt.Errorf("archive runtime helper: %w", err)
	}
	if _, err := archive.Write(content); err != nil {
		return fmt.Errorf("archive runtime helper: %w", err)
	}
	if err := archive.Close(); err != nil {
		return fmt.Errorf("archive runtime helper: %w", err)
	}
	if _, err := e.client.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{DestinationPath: filepath.Dir(target), Content: &buffer}); err != nil {
		return fmt.Errorf("install runtime helper in Dev Container: %w", err)
	}
	return nil
}

func (e *Engine) probeRemoteEnvironment(ctx context.Context, environment *devcontainer.State) (map[string]string, error) {
	if environment.Configuration.UserEnvProbe == "none" {
		return map[string]string{}, nil
	}
	flag := "-lc"
	switch environment.Configuration.UserEnvProbe {
	case "loginInteractiveShell":
		flag = "-lic"
	case "interactiveShell":
		flag = "-ic"
	}
	shell, err := e.ResolveRemoteUserShell(ctx, environment)
	if err != nil {
		return nil, err
	}
	stdout, _, err := e.exec(ctx, environment.PrimaryContainerID, environment.RemoteUser, environment.RemoteWorkdir, []string{shell, flag, "env -0"}, nil, nil, io.Discard, io.Discard, true)
	if err != nil {
		return nil, fmt.Errorf("probe Dev Container user environment: %w", err)
	}
	result := map[string]string{}
	for _, item := range bytes.Split(stdout, []byte{0}) {
		name, value, ok := bytes.Cut(item, []byte{'='})
		if ok && len(name) > 0 {
			result[string(name)] = string(value)
		}
	}
	return result, nil
}

// RemoteUserIDs resolves the effective UID and GID used for remote execution.
func (e *Engine) RemoteUserIDs(ctx context.Context, environment *devcontainer.State) (int, int, error) {
	stdout, _, err := e.exec(ctx, environment.PrimaryContainerID, environment.RemoteUser, "/", []string{"/bin/sh", "-c", "id -u && id -g"}, nil, nil, io.Discard, io.Discard, true)
	if err != nil {
		return 0, 0, fmt.Errorf("resolve Dev Container remote user IDs: %w", err)
	}
	fields := strings.Fields(string(stdout))
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("resolve Dev Container remote user IDs: expected UID and GID")
	}
	uid, uidErr := strconv.ParseUint(fields[0], 10, 32)
	gid, gidErr := strconv.ParseUint(fields[1], 10, 32)
	if uidErr != nil || gidErr != nil || uid == 1<<32-1 || gid == 1<<32-1 {
		return 0, 0, fmt.Errorf("resolve Dev Container remote user IDs: invalid UID or GID")
	}
	return int(uid), int(gid), nil
}

// ResolveRemoteUserShell returns the current login shell configured for the
// Dev Container remote user. The lookup happens at attachment time because a
// lifecycle command may update the container user database after creation.
func (e *Engine) ResolveRemoteUserShell(ctx context.Context, environment *devcontainer.State) (string, error) {
	if environment == nil || environment.PrimaryContainerID == "" || strings.TrimSpace(environment.RemoteUser) == "" {
		return "", fmt.Errorf("resolve Dev Container login shell: remote user is incomplete")
	}
	stdout, stderr, err := e.exec(ctx, environment.PrimaryContainerID, environment.RemoteUser, environment.RemoteWorkdir, []string{"/bin/sh", "-c", resolveUserShellScript, "sh", environment.RemoteUser}, nil, nil, io.Discard, io.Discard, true)
	if err != nil {
		message := strings.TrimSpace(string(stderr))
		if message == "" {
			return "", fmt.Errorf("resolve Dev Container login shell: %w", err)
		}
		return "", fmt.Errorf("resolve Dev Container login shell: %s: %w", message, err)
	}
	shell := strings.TrimSpace(string(stdout))
	if !strings.HasPrefix(shell, "/") || strings.ContainsAny(shell, "\x00\r\n") {
		return "", fmt.Errorf("resolve Dev Container login shell: invalid path %q", shell)
	}
	return shell, nil
}
