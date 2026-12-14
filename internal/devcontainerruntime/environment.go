// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package devcontainerruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"gitea.dev/codespace/devcontainer"
	containerdocker "gitea.dev/codespace/devcontainer/docker"
)

// RuntimeEnvironmentPath is the Agent-generated authorization environment.
const RuntimeEnvironmentPath = "/run/codespace/environment/env.sh"

// RuntimeGitExportDirectory contains the credentials owned by the Dev Container user.
const RuntimeGitExportDirectory = "/run/codespace/export/git"

const containerGitDirectory = "/var/lib/gitea-codespace/git"

// RuntimeSystemdDropInPath is prepared before starting the Dev Container.
const RuntimeSystemdDropInPath = "/run/codespace/environment/systemd.conf"

// ContainerSystemdEnvironmentPath is read by systemd when starting services.
const ContainerSystemdEnvironmentPath = "/var/lib/gitea-codespace/environment/systemd.env"

const containerEnvironmentPath = "/var/lib/gitea-codespace/environment/env.sh"
const containerProfilePath = "/etc/profile.d/gitea-codespace.sh"
const containerSystemdDropInPath = "/etc/systemd/system/service.d/60-gitea-codespace-environment.conf"

// RuntimeSystemdDropIn gives system services the same trust as interactive tools.
const RuntimeSystemdDropIn = "[Service]\nEnvironmentFile=" + ContainerSystemdEnvironmentPath +
	"\nEnvironment=SSL_CERT_FILE=" + containerCABundlePath +
	"\nEnvironment=NODE_EXTRA_CA_CERTS=" + containerPlatformCAPath + "\n"

func prepareRuntimeAccess(ctx context.Context, engine *containerdocker.Engine, state *devcontainer.State) error {
	uid, gid, err := engine.RemoteUserIDs(ctx, state)
	if err != nil {
		return err
	}
	// remoteUser may retain its image UID when updateRemoteUserUID is false.
	for _, path := range []string{
		RuntimeEnvironmentPath, RuntimeGitExportDirectory,
		filepath.Join(RuntimeGitExportDirectory, "token"), filepath.Join(RuntimeGitExportDirectory, "id"),
		filepath.Join(RuntimeGitExportDirectory, "id.pub"), filepath.Join(RuntimeGitExportDirectory, "known_hosts"),
	} {
		if err := os.Chown(path, uid, gid); err != nil {
			return fmt.Errorf("set runtime access owner for %s: %w", path, err)
		}
	}
	if err := engine.Run(ctx, state.PrimaryContainerID, state.RemoteUser, "/", []string{"/bin/sh", "-c", `for path do test -r "$path" || exit 1; done`, "sh", containerEnvironmentPath, containerGitDirectory + "/token", containerGitDirectory + "/id", containerGitDirectory + "/known_hosts"}, nil, nil); err != nil {
		return fmt.Errorf("read runtime access files as remote user: %w", err)
	}
	if err := engine.Run(ctx, state.PrimaryContainerID, "0", "/", []string{"mkdir", "-p", "/etc/profile.d"}, nil, nil); err != nil {
		return fmt.Errorf("prepare runtime environment profile directory: %w", err)
	}
	profile := fmt.Sprintf("if [ -r %s ]; then\n  . %s\nfi\n", containerEnvironmentPath, containerEnvironmentPath)
	if err := engine.CopyContent(ctx, state.PrimaryContainerID, containerProfilePath, 0o644, []byte(profile)); err != nil {
		return fmt.Errorf("install runtime environment profile: %w", err)
	}
	return nil
}
