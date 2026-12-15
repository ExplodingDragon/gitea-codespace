// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"gitea.dev/codespace/devcontainer"
)

// testdataFS keeps the real-container fixtures available when the compiled test
// binary is copied into a Kubernetes Runtime Pod.
//
//go:embed all:testdata
var testdataFS embed.FS

func e2eHostUser() devcontainer.HostUser {
	return devcontainer.HostUser{
		Name: os.Getenv("USER"), Home: os.Getenv("HOME"),
		UID: uint32(os.Getuid()), GID: uint32(os.Getgid()),
	}
}

func createE2EContainer(t *testing.T, fixture string, timeout time.Duration, options CreateOptions) (context.Context, *Engine, *devcontainer.State) {
	t.Helper()
	if os.Getenv("CODESPACE_E2E") != "1" {
		t.Skip("run make test-e2e to verify Dev Container interoperability")
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	options.OwnerID = "devcontainer-e2e-" + uuid.NewV4().String()
	options.HostUser = e2eHostUser()
	options.Workspace = t.TempDir()
	options.AllowedPathRoot = options.Workspace
	if fixture != "" {
		files, err := fs.Sub(testdataFS, "testdata/"+fixture)
		require.NoError(t, err)
		require.NoError(t, os.CopyFS(options.Workspace, files))
		options.Source = devcontainer.Source{Path: ".devcontainer/devcontainer.json"}
	}

	engine, err := New(ctx, os.Stdout, os.Stderr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.Close() })
	state, err := engine.Create(ctx, options)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := engine.Delete(cleanupCtx, state); err != nil {
			t.Errorf("delete Dev Container: %v", err)
		}
	})
	return ctx, engine, state
}

func TestDockerE2EOfficialInterop(t *testing.T) {
	var readyStage devcontainer.LifecycleStage
	ctx, engine, state := createE2EContainer(t, "official-interop", 15*time.Minute, CreateOptions{
		Ready: func(_ *devcontainer.State, stage devcontainer.LifecycleStage) error {
			readyStage = stage
			return nil
		},
	})
	require.Equal(t, devcontainer.LifecycleStageUpdateContent, readyStage)
	require.NotEmpty(t, state.ComposeProject)
	require.Equal(t, "workspace", state.PrimaryService)
	require.Len(t, state.RelatedContainerIDs, 1)
	assertOfficialInteropEnvironment(t, ctx, engine, state, 1, 0)
	require.NoError(t, engine.RunPostAttach(ctx, state, nil))

	firstContainerID := state.PrimaryContainerID
	_, err := engine.Stop(ctx, state)
	require.NoError(t, err)
	resumed, err := engine.Start(ctx, state, e2eHostUser(), nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, firstContainerID, resumed.PrimaryContainerID)
	require.NoError(t, engine.RunPostAttach(ctx, resumed, nil))
	assertOfficialInteropEnvironment(t, ctx, engine, resumed, 2, 2)
}

func assertOfficialInteropEnvironment(t *testing.T, ctx context.Context, engine *Engine, state *devcontainer.State, startCount, attachCount int) {
	t.Helper()
	require.Equal(t, "/workspace", filepath.Clean(state.RemoteWorkdir))
	command := fmt.Sprintf(`
test "$(id -u)" = %d
test "$(id -g)" = %d
test "$IMAGE_VALUE" = image-metadata
test "$REPOSITORY_VALUE" = repository
test "$FROM_IMAGE" = image-metadata
test "$REMOTE_VALUE" = repository
test "$IMAGE_REMOTE" = image-metadata
command -v zsh >/dev/null
test "$(cat /workspace/.image-on-create)" = image
test "$(cat /workspace/.on-create)" = repository
test "$(cat /workspace/.update-content)" = update
test "$(cat /workspace/.post-create-first)" = first
test "$(cat /workspace/.post-create-second)" = second
test "$(wc -c < /workspace/.initialize)" = %d
test "$(wc -c < /workspace/.post-start)" = %d
if [ %d -gt 0 ]; then test "$(wc -c < /workspace/.post-attach)" = %d; fi`,
		os.Getuid(), os.Getgid(), startCount, startCount, attachCount, attachCount)
	require.NoError(t, runE2EScript(ctx, engine, state, command))
}

func TestDockerE2EImageSource(t *testing.T) {
	ctx, engine, state := createE2EContainer(t, "image-source", 10*time.Minute, CreateOptions{})
	require.Empty(t, state.ComposeProject)
	require.NotEmpty(t, state.Configuration.Image)
	require.NotContains(t, state.RemoteEnvironment, "REMOVE_FROM_REMOTE")
	require.NoError(t, runE2EScript(ctx, engine, state, `
		test "$IMAGE_SOURCE" = ready
		test "$(cat .image-source-created)" = created
		test "$(hostname)" = devcontainer-image-source
		test "$(local-feature)" = local-feature`))
}

func TestDockerE2EBuildSource(t *testing.T) {
	ctx, engine, state := createE2EContainer(t, "build-source", 10*time.Minute, CreateOptions{})
	require.NoError(t, runE2EScript(ctx, engine, state, `
		test "$BUILD_SOURCE" = ready
		test "$(cat .build-source-created)" = created`))
}

func TestDockerE2EDockerInDockerFeature(t *testing.T) {
	// The nested daemon pulls hello-world from inside the Dev Container.
	proxy := make(map[string]string)
	for _, name := range devcontainer.ProxyVariableNames() {
		if value := os.Getenv(name); value != "" {
			proxy[name] = value
		}
	}
	ctx, engine, state := createE2EContainer(t, "", time.Hour, CreateOptions{
		PlatformEnvironment: proxy,
		Source: devcontainer.Source{Content: `{
			"image": "mcr.microsoft.com/devcontainers/base:debian",
			"features": {
				"ghcr.io/devcontainers/features/docker-in-docker:2": {"moby": false}
			}
		}`},
	})
	err := runE2EScript(ctx, engine, state, `
		for i in $(seq 1 60); do
			docker info >/dev/null 2>&1 && break
			sleep 1
		done
		docker run --rm hello-world >/dev/null`)
	if err != nil {
		if logErr := engine.Run(ctx, state.PrimaryContainerID, "root", "/", []string{"cat", "/tmp/dockerd.log"}, nil, nil); logErr != nil {
			t.Logf("read Docker daemon log: %v", logErr)
		}
		t.Fatalf("verify Docker-in-Docker environment: %v", err)
	}
}

func runE2EScript(ctx context.Context, engine *Engine, state *devcontainer.State, script string) error {
	return engine.Run(ctx, state.PrimaryContainerID, state.RemoteUser, state.RemoteWorkdir, []string{"/bin/sh", "-eu", "-c", script}, state.RemoteEnvironment, nil)
}
