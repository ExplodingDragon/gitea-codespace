// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"github.com/stretchr/testify/require"
)

func TestRuntimeNetworkHasUsableMTU(t *testing.T) {
	interfaces := []net.Interface{
		{Flags: net.FlagUp | net.FlagLoopback, MTU: 65536},
		{Flags: 0, MTU: 1200},
		{Flags: net.FlagUp, MTU: 1500},
		{Flags: net.FlagUp, MTU: 1450},
	}
	require.Equal(t, 1450, runtimeNetworkMTU(interfaces))
	require.Zero(t, runtimeNetworkMTU(interfaces[:2]))
}

func TestRuntimeDockerExit(t *testing.T) {
	for _, action := range []string{"exit", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			input, writer, err := os.Pipe()
			require.NoError(t, err)
			defer input.Close()
			defer writer.Close()
			reader, output, err := os.Pipe()
			require.NoError(t, err)
			defer reader.Close()
			defer output.Close()
			command := exec.Command("/bin/sh", "-c", "trap 'exit 0' TERM; printf x; read -r line; exit 17")
			command.Stdin, command.Stdout = input, output
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			require.NoError(t, command.Start())
			daemon := &DockerDaemon{command: command, done: make(chan struct{})}
			go func() { daemon.err = command.Wait(); close(daemon.done) }()
			runtime := &Runtime{docker: daemon, target: &agentv1.AccessTarget{Ready: true}}
			defer func() { _ = runtime.Close() }()
			require.NoError(t, reader.SetReadDeadline(time.Now().Add(3*time.Second)))
			_, err = io.ReadFull(reader, make([]byte, 1))
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			observed := make(chan error, 1)
			go func() { observed <- runtime.MonitorDocker(ctx) }()
			if action == "exit" {
				_, err = io.WriteString(writer, "exit\n")
				require.NoError(t, err)
				require.ErrorContains(t, <-observed, "docker daemon exited unexpectedly")
				require.ErrorContains(t, daemon.Close(), "exit status 17")
			} else {
				require.NoError(t, runtime.Close())
				require.NoError(t, <-observed)
				require.NoError(t, runtime.Close())
			}
			runtime.mu.RLock()
			target := runtime.target
			runtime.mu.RUnlock()
			require.Nil(t, target)
		})
	}
}
