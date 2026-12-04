// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package devcontainerruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"gitea.dev/codespace/devcontainer"
	containerdocker "gitea.dev/codespace/devcontainer/docker"
	"gitea.dev/codespace/internal/runtimeplatform"
	"github.com/stretchr/testify/require"
)

func TestGitConfigurationCreateAndResume(t *testing.T) {
	t.Parallel()
	for _, installed := range []bool{true, false} {
		t.Run(fmt.Sprintf("git-installed=%t", installed), func(t *testing.T) {
			home := t.TempDir()
			gitDirectory := t.TempDir()
			tokenPath := filepath.Join(gitDirectory, "token")
			require.NoError(t, os.WriteFile(tokenPath, []byte("first-token"), 0o600))
			gitBinary, err := exec.LookPath("git")
			require.NoError(t, err)
			environment := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
			git := func(arguments ...string) string {
				t.Helper()
				command := exec.CommandContext(t.Context(), gitBinary, arguments...)
				command.Env = environment
				output, err := command.CombinedOutput()
				require.NoError(t, err, string(output))
				return strings.TrimSpace(string(output))
			}
			git("config", "--global", "alias.review", "log --oneline")
			git("config", "--global", "credential.helper", `!f() { printf 'username=old-user\npassword=old-token\n\n'; }; f`)
			searchPath := os.Getenv("PATH")
			if !installed {
				searchPath = t.TempDir()
				sed, err := exec.LookPath("sed")
				require.NoError(t, err)
				require.NoError(t, os.Symlink(sed, filepath.Join(searchPath, "sed")))
			}
			for _, refresh := range []bool{false, true, true} {
				command := exec.CommandContext(t.Context(), "/bin/sh", "-c", configureGitScript)
				command.Env = []string{
					"HOME=" + home, "PATH=" + searchPath, "GIT_CONFIG_NOSYSTEM=1",
					"GITEA_URL=https://gitea.example.com", "GITEA_GIT_USER_NAME=Developer", "GITEA_GIT_USER_EMAIL=developer@example.com",
					"GITEA_WORKSPACE=/workspaces/project", fmt.Sprintf("GITEA_REFRESH_GIT_ACCESS=%t", refresh),
					"GITEA_CREDENTIAL_HELPER=" + runtimeplatform.GitCredentialHelper(tokenPath),
					"GITEA_SSH_COMMAND=" + runtimeplatform.GitSSHCommand(gitDirectory), "GITEA_CA_BUNDLE=/platform/trust.pem",
				}
				output, err := command.CombinedOutput()
				require.NoError(t, err, string(output))
				if !refresh {
					git("config", "--global", "user.name", "User choice")
				}
				require.Equal(t, "User choice", git("config", "--global", "user.name"))
				require.Equal(t, "log --oneline", git("config", "--global", "alias.review"))
				require.Equal(t, runtimeplatform.GitCredentialHelper(tokenPath), git("config", "--global", "--get-all", "credential.https://gitea.example.com.helper"))
				require.Equal(t, runtimeplatform.GitSSHCommand(gitDirectory), git("config", "--global", "core.sshCommand"))
				require.Equal(t, "/platform/trust.pem", git("config", "--global", "http.https://gitea.example.com/.sslCAInfo"))
			}
			command := exec.CommandContext(t.Context(), gitBinary, "credential", "fill")
			command.Env = environment
			command.Stdin = strings.NewReader("protocol=https\nhost=gitea.example.com\n\n")
			output, err := command.CombinedOutput()
			require.NoError(t, err, string(output))
			require.Contains(t, string(output), "password=first-token\n")
		})
	}
}

func TestNativeRemoteGroupsFollowAllocation(t *testing.T) {
	directory := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(directory, "passwd"), []byte("root:x:0:0::/root:/bin/sh\ndeveloper:x:1000:1000::/home/developer:/bin/sh\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "group"), []byte("video:x:44:other\ndeveloper:x:1000:developer\n"), 0o644))
	script := strings.ReplaceAll(configureNativeGroupsScript, "/etc/", directory+"/")
	for _, groups := range [][]string{{"44", "109"}, {"110"}} {
		arguments := append([]string{"-c", script, "sh", "1000"}, groups...)
		output, err := exec.CommandContext(t.Context(), "/bin/sh", arguments...).CombinedOutput()
		require.NoError(t, err, string(output))
		content, err := os.ReadFile(filepath.Join(directory, "group"))
		require.NoError(t, err)
		want := "video:x:44:other\ndeveloper:x:1000:developer\n"
		for _, gid := range groups {
			want += "codespace-device-" + gid + ":x:" + gid + ":developer\n"
		}
		require.Equal(t, want, string(content))
	}
	output, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", script, "sh", "developer:1000", "44").CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "without an explicit group")
}

func TestWebIDEUserLookupFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("OSType", "linux")
		case strings.HasSuffix(r.URL.Path, "/version"):
			_, _ = io.WriteString(w, `{"Os":"linux","Arch":"amd64","ApiVersion":"1.51"}`)
		case strings.HasSuffix(r.URL.Path, "/containers/container/exec"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"unable to find user developer"}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
	t.Setenv("DOCKER_API_VERSION", "1.51")
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("DOCKER_CONTEXT", "")
	engine, err := containerdocker.New(t.Context(), io.Discard, io.Discard)
	require.NoError(t, err)
	defer engine.Close()
	state := &devcontainer.State{PrimaryContainerID: "container", RemoteUser: "developer"}
	err = startWebIDE(t.Context(), engine, state, nil, WebIDEConfiguration{Provider: "vscode"}, true, io.Discard)
	require.ErrorContains(t, err, "resolve Dev Container remote user IDs")
	require.ErrorContains(t, err, "unable to find user developer")
}

func TestContainerStopLifecycle(t *testing.T) {
	for _, test := range []struct {
		action string
		cancel bool
	}{{action: "stop"}, {action: "delete"}, {action: "stop", cancel: true}, {action: "delete", cancel: true}} {
		t.Run(fmt.Sprintf("%s/canceled=%t", test.action, test.cancel), func(t *testing.T) {
			var stopped atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("OSType", "linux")
				case strings.HasSuffix(r.URL.Path, "/version"):
					_, _ = fmt.Fprint(w, `{"Os":"linux","Arch":"amd64","ApiVersion":"1.51"}`)
				case strings.HasSuffix(r.URL.Path, "/containers/container/stop"):
					stopped.Store(true)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
			t.Setenv("DOCKER_API_VERSION", "1.51")
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			t.Setenv("DOCKER_CONTEXT", "")
			state := &devcontainer.State{Version: devcontainer.StateFormatVersion, ID: "environment", OwnerID: "runtime", PrimaryContainerID: "container", ConfigurationPath: "/workspace/devcontainer.json", ConfigurationSHA256: strings.Repeat("a", 64), Workspace: "/workspace", WorkspaceFolder: "/workspace", RemoteWorkdir: "/workspace", RemoteUser: "root"}
			var output bytes.Buffer
			closedAccess := false
			lifecycleCalled := false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			outcome, err := Apply(ctx, Request{
				Action: test.action, OwnerID: "runtime", OperationVersion: 2, Environment: state,
				DevContainer: Configuration{LifecycleScript: "exit 1"},
				RunTemplateLifecycle: func(context.Context, string, func(context.Context) error) error {
					lifecycleCalled = true
					return errors.New("stop hook failed")
				},
				BeforeContainerStop: func() {
					closedAccess = true
					if test.cancel {
						cancel()
					}
				},
			}, nil, &output)
			if test.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				require.Same(t, state, outcome.Environment)
			}
			require.Equal(t, !test.cancel, stopped.Load())
			require.True(t, closedAccess)
			require.Equal(t, test.action == "stop", lifecycleCalled)
			if test.action == "stop" {
				require.Contains(t, output.String(), "stop hook failed")
			}
		})
	}
}
