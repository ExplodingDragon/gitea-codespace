// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"strings"
	"testing"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
)

type diagnosticClient struct {
	client.APIClient
	tty  bool
	logs string
}

func (*diagnosticClient) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{Items: []container.Summary{{ID: "primary"}, {ID: "sidecar"}}}, nil
}

func (c *diagnosticClient) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{Container: container.InspectResponse{State: &container.State{ExitCode: 255}, Config: &container.Config{Tty: c.tty}}}, nil
}

func (c *diagnosticClient) ContainerLogs(_ context.Context, _ string, _ client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	if c.tty {
		return io.NopCloser(strings.NewReader(c.logs)), nil
	}
	var output bytes.Buffer
	output.Write(dockerStreamFrame(stdcopy.Stdout, c.logs[:len(c.logs)/2]))
	output.Write(dockerStreamFrame(stdcopy.Stderr, c.logs[len(c.logs)/2:]))
	return io.NopCloser(&output), nil
}

func dockerStreamFrame(stream stdcopy.StdType, payload string) []byte {
	frame := make([]byte, 8, 8+len(payload))
	frame[0] = byte(stream)
	binary.BigEndian.PutUint32(frame[4:], uint32(len(payload)))
	return append(frame, payload...)
}

func TestDiagnosticsLogTail(t *testing.T) {
	for _, tty := range []bool{false, true} {
		for _, large := range []bool{false, true} {
			name := "multiplexed"
			if tty {
				name = "tty"
			}
			if large {
				name += " limited"
			}
			t.Run(name, func(t *testing.T) {
				logs := "systemd failed\n"
				if large {
					logs += strings.Repeat("complete line\n", 3000) + strings.Repeat("partial-credential", 4000)
				}
				var output bytes.Buffer
				engine := &Engine{client: &diagnosticClient{tty: tty, logs: logs}, stderr: &output}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				engine.WriteDiagnostics(ctx, "owner")
				require.Contains(t, output.String(), "systemd failed\n")
				if large {
					require.Contains(t, output.String(), "64 KiB diagnostic limit")
					require.NotContains(t, output.String(), "partial-credential")
					require.Less(t, output.Len(), 65*1024)
				} else {
					require.Equal(t, 2, strings.Count(output.String(), "systemd failed"))
				}
			})
		}
	}
}
