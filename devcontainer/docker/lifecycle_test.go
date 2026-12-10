// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitea.dev/codespace/devcontainer"
)

type creationCleanupClient struct {
	client.APIClient
	t          *testing.T
	removeErr  error
	removeCall int
}

func (c *creationCleanupClient) ContainerRemove(ctx context.Context, id string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	c.removeCall++
	require.NoError(c.t, ctx.Err())
	deadline, ok := ctx.Deadline()
	require.True(c.t, ok, "creation cleanup must have a deadline")
	require.Positive(c.t, time.Until(deadline))
	require.LessOrEqual(c.t, time.Until(deadline), time.Minute)
	if c.removeErr != nil {
		return client.ContainerRemoveResult{}, c.removeErr
	}
	return c.APIClient.ContainerRemove(ctx, id, options)
}

type creationCompose struct {
	composeapi.Compose
	client     client.APIClient
	project    *composetypes.Project
	containers []composeapi.ContainerSummary
	upErr      error
	downCall   int
}

func (c *creationCompose) Up(ctx context.Context, project *composetypes.Project, _ composeapi.UpOptions) error {
	c.project = project
	_, err := c.client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{Image: project.Services["workspace"].Image, Labels: project.Services["workspace"].Labels}, Name: "workspace"})
	return errors.Join(err, c.upErr)
}

func (c *creationCompose) Ps(context.Context, string, composeapi.PsOptions) ([]composeapi.ContainerSummary, error) {
	return c.containers, nil
}

func (c *creationCompose) Down(ctx context.Context, _ string, options composeapi.DownOptions) error {
	c.downCall++
	if options.Volumes {
		return errors.New("creation cleanup must preserve volumes")
	}
	_, err := c.client.ContainerRemove(ctx, "container", client.ContainerRemoveOptions{Force: true})
	return err
}

func TestCreateResourceCleanup(t *testing.T) {
	t.Run("configuration", func(t *testing.T) {
		engine := &Engine{stdout: io.Discard}
		failure := errors.New("invalid platform customization")
		state, err := engine.Create(t.Context(), CreateOptions{
			OwnerID: "owner", Workspace: t.TempDir(), Source: devcontainer.Source{Content: `{"image":"alpine:latest"}`},
			MutateConfiguration: func(*devcontainer.ResolvedConfiguration) error { return failure },
		})
		require.ErrorIs(t, err, failure)
		require.Nil(t, state)
	})
	for _, scenario := range []string{"start", "runArgs", "prepare", "cancel", "cleanup error", "diagnostics unavailable", "logs unavailable", "compose start", "compose empty", "compose service user", "compose repository user", "compose metadata user", "ready failure", "post-ready failure", "success"} {
		t.Run(scenario, func(t *testing.T) {
			workspace := t.TempDir()
			configuration := map[string]any{"image": "alpine:latest", "remoteUser": "root", "userEnvProbe": "none"}
			if scenario == "post-ready failure" {
				configuration["postCreateCommand"] = "true"
			}
			useCompose := strings.HasPrefix(scenario, "compose")
			success := scenario == "success" || strings.HasSuffix(scenario, " user")
			wantUser := "image-user"
			if useCompose {
				delete(configuration, "image")
				configuration["dockerComposeFile"], configuration["service"] = "compose.yaml", "workspace"
				composeFile := "services:\n  workspace:\n    image: alpine:latest\n"
				if scenario == "compose service user" || scenario == "compose repository user" {
					composeFile += "    user: service-user\n"
					wantUser = "service-user"
				}
				if scenario == "compose repository user" {
					configuration["containerUser"] = "repository-user"
					wantUser = "repository-user"
				}
				require.NoError(t, os.WriteFile(filepath.Join(workspace, "compose.yaml"), []byte(composeFile), 0o600))
			} else if scenario == "runArgs" {
				configuration["runArgs"] = []string{"--hostname", "workspace"}
			}
			if scenario == "success" || scenario == "runArgs" {
				configuration["appPort"] = []any{8000, "127.0.0.1:9000:90", "[::1]:9001:90"}
			}
			data, err := json.Marshal(configuration)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(workspace, "devcontainer.json"), data, 0o600))

			var mu sync.Mutex
			var exists bool
			var prepared bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				defer func() { _, _ = io.Copy(io.Discard, r.Body) }()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("OSType", "linux")
				case strings.HasSuffix(r.URL.Path, "/version"):
					_, _ = io.WriteString(w, `{"Os":"linux","Arch":"amd64","ApiVersion":"1.51"}`)
				case strings.HasSuffix(r.URL.Path, "/containers/json"):
					if exists {
						_, _ = io.WriteString(w, `[{"Id":"container"}]`)
					} else {
						_, _ = io.WriteString(w, `[]`)
					}
				case strings.HasSuffix(r.URL.Path, "/networks"):
					_, _ = io.WriteString(w, `[]`)
				case strings.HasSuffix(r.URL.Path, "/volumes"):
					_, _ = io.WriteString(w, `{"Volumes":[]}`)
				case strings.HasSuffix(r.URL.Path, "/images/create"):
					_, _ = io.WriteString(w, `{}`)
				case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
					_, _ = io.WriteString(w, `{"Id":"image","Os":"linux","Architecture":"amd64","Config":{"User":"root","Labels":{"devcontainer.metadata":"{\"containerUser\":\"image-user\"}"}}}`)
				case strings.HasSuffix(r.URL.Path, "/containers/create"):
					if scenario == "success" || scenario == "runArgs" {
						var request struct {
							ExposedPorts json.RawMessage
							HostConfig   struct{ PortBindings json.RawMessage }
						}
						if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						assert.JSONEq(t, `{"8000/tcp":{},"90/tcp":{}}`, string(request.ExposedPorts))
						assert.JSONEq(t, `{"8000/tcp":[{"HostIp":"127.0.0.1","HostPort":"8000"}],"90/tcp":[{"HostIp":"127.0.0.1","HostPort":"9000"},{"HostIp":"::1","HostPort":"9001"}]}`, string(request.HostConfig.PortBindings))
					}
					exists = true
					_, _ = io.WriteString(w, `{"Id":"container"}`)
				case strings.HasSuffix(r.URL.Path, "/containers/container/start"):
					if scenario == "start" || scenario == "runArgs" {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, `{"message":"start failed"}`)
					}
				case strings.HasSuffix(r.URL.Path, "/containers/container/json"):
					if prepared && scenario == "diagnostics unavailable" {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, `{"message":"inspect failed"}`)
						return
					}
					_, _ = io.WriteString(w, `{"Id":"container","State":{"Running":true,"OOMKilled":false,"ExitCode":137},"Config":{"User":"root","Env":["SECRET=not-a-diagnostic"]}}`)
				case strings.HasSuffix(r.URL.Path, "/containers/container/logs"):
					require.Equal(t, "200", r.URL.Query().Get("tail"))
					require.True(t, exists, "diagnostics must precede container cleanup")
					if scenario == "logs unavailable" {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, `{"message":"log driver does not support reading"}`)
						return
					}
					_, _ = w.Write(dockerStreamFrame(stdcopy.Stderr, "systemd: Failed to create /init.scope control group\n"))
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/container"):
					exists = false
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected Docker request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
			t.Setenv("DOCKER_API_VERSION", "1.51")
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			t.Setenv("DOCKER_CONTEXT", "")
			var output bytes.Buffer
			engine, err := New(t.Context(), io.Discard, &output)
			require.NoError(t, err)
			defer engine.Close()
			cleanup := &creationCleanupClient{APIClient: engine.client, t: t}
			engine.client = cleanup
			compose := &creationCompose{client: cleanup}
			if useCompose && success {
				compose.containers = []composeapi.ContainerSummary{{ID: "container", Service: "workspace"}}
			}
			engine.compose = compose
			failure, cleanupFailure := errors.New("preparation failed"), errors.New("cleanup failed")
			if scenario == "compose start" {
				compose.upErr = failure
			}
			if scenario == "cleanup error" {
				cleanup.removeErr = cleanupFailure
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ready := false
			state, err := engine.Create(ctx, CreateOptions{
				Debug:   true,
				OwnerID: "owner", Workspace: workspace, Source: devcontainer.Source{Path: "devcontainer.json"},
				PrepareLifecycle: func(context.Context, *Engine, *devcontainer.State) error {
					mu.Lock()
					prepared = true
					mu.Unlock()
					if success || scenario == "ready failure" || scenario == "post-ready failure" {
						return nil
					}
					if scenario == "cancel" {
						cancel()
					}
					return failure
				},
				Ready: func(_ *devcontainer.State, stage devcontainer.LifecycleStage) error {
					require.True(t, prepared)
					require.False(t, ready)
					require.Equal(t, devcontainer.LifecycleStageUpdateContent, stage)
					ready = true
					if scenario == "ready failure" {
						return failure
					}
					return nil
				},
				RunLifecycle: func(_ context.Context, stage devcontainer.LifecycleStage, _ func(context.Context) error) error {
					require.Equal(t, devcontainer.LifecycleStagePostCreate, stage)
					require.True(t, ready)
					return failure
				},
			})
			if success {
				require.NoError(t, err)
				require.NotNil(t, state)
				require.Zero(t, cleanup.removeCall)
				require.Equal(t, wantUser, state.Configuration.ContainerUser)
				if useCompose {
					require.Equal(t, wantUser, compose.project.Services["workspace"].User)
				}
				return
			}
			require.Nil(t, state)
			switch scenario {
			case "start", "runArgs":
				require.ErrorContains(t, err, "start failed")
			case "compose empty":
				require.ErrorContains(t, err, `service "workspace" did not create a container`)
			default:
				require.ErrorIs(t, err, failure)
			}
			if scenario == "cleanup error" {
				require.ErrorIs(t, err, cleanupFailure)
			}
			if scenario == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
				require.Zero(t, cleanup.removeCall)
			} else {
				require.Equal(t, 1, cleanup.removeCall)
			}
			if scenario == "diagnostics unavailable" {
				require.Contains(t, output.String(), "state unavailable")
			} else {
				require.Contains(t, output.String(), `"exitCode":137`)
				require.Contains(t, output.String(), `"oomKilled":false`)
				if scenario == "logs unavailable" {
					require.Contains(t, output.String(), "logs unavailable")
				} else {
					require.Contains(t, output.String(), "systemd: Failed to create /init.scope control group")
				}
			}
			require.NotContains(t, output.String(), "not-a-diagnostic")
			if useCompose {
				require.Equal(t, 1, compose.downCall)
			}
		})
	}
}
