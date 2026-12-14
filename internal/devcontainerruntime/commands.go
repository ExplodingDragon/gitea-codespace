// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package devcontainerruntime

import (
	"context"
	_ "embed"
	"fmt"

	containerdocker "gitea.dev/codespace/devcontainer/docker"
)

//go:embed builtin/endpoint.sh
var endpointScript []byte

//go:embed builtin/event.sh
var eventScript []byte

//go:embed builtin/gt.sh
var giteaCLIWrapper []byte

//go:embed builtin/install-gitea-cli.sh
var installGiteaCLIScript string

const (
	// ContainerRuntimeBinary serves SFTP and the in-container platform commands.
	ContainerRuntimeBinary  = "/usr/local/libexec/gitea-codespace-runtime"
	containerEndpointBinary = "/usr/local/bin/gitea-codespace-endpoint"
	containerEventBinary    = "/usr/local/bin/gitea-codespace-event"
	platformGiteaCLIPath    = "/usr/local/libexec/gitea-codespace/gt"
	containerGiteaCLIPath   = "/usr/local/bin/gt"
)

func configureRuntimeCommands(ctx context.Context, engine *containerdocker.Engine, containerID string, installGiteaCLI bool) error {
	if err := engine.Run(ctx, containerID, "0", "/", []string{"mkdir", "-p", "/usr/local/libexec", "/usr/local/bin"}, nil, nil); err != nil {
		return fmt.Errorf("prepare platform directories in Dev Container: %w", err)
	}
	for _, command := range []struct {
		path   string
		script []byte
	}{
		{containerEndpointBinary, endpointScript},
		{containerEventBinary, eventScript},
	} {
		if err := engine.CopyContent(ctx, containerID, command.path, 0o755, command.script); err != nil {
			return err
		}
	}
	if installGiteaCLI {
		if err := engine.Run(ctx, containerID, "0", "/", []string{"/bin/sh", "-c", installGiteaCLIScript}, nil, nil); err != nil {
			return fmt.Errorf("install Gitea CLI in Dev Container: %w", err)
		}
		return engine.CopyContent(ctx, containerID, containerGiteaCLIPath, 0o755, giteaCLIWrapper)
	}
	return nil
}
