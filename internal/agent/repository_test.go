// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace/devcontainer"
	"gitea.dev/codespace/internal/runtimeplatform"
	"github.com/stretchr/testify/require"
)

func TestGitCredentialHelperRefreshAndOperations(t *testing.T) {
	t.Parallel()
	tokenPath := filepath.Join(t.TempDir(), "user's token")
	environment := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	for _, token := range []string{"first-token", "replacement-token"} {
		require.NoError(t, replaceFileAtomically(tokenPath, []byte(token), 0o600, nil))
		command := exec.CommandContext(t.Context(), "git", "-c", "credential.helper=", "-c", "credential.helper="+runtimeplatform.GitCredentialHelper(tokenPath), "credential", "fill")
		command.Env = environment
		command.Stdin = strings.NewReader("protocol=https\nhost=gitea.example.com\n\n")
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		require.Contains(t, string(output), "password="+token+"\n")
	}
	require.NoError(t, os.Remove(tokenPath))
	for _, operation := range []string{"approve", "reject"} {
		command := exec.CommandContext(t.Context(), "git", "-c", "credential.helper=", "-c", "credential.helper="+runtimeplatform.GitCredentialHelper(tokenPath), "credential", operation)
		command.Env = environment
		command.Stdin = strings.NewReader("protocol=https\nhost=gitea.example.com\nusername=codespace\npassword=secret-token\n\n")
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		require.Empty(t, string(output))
	}
	command := exec.CommandContext(t.Context(), "/bin/sh", "-c", strings.TrimPrefix(runtimeplatform.GitCredentialHelper(tokenPath), "!")+" get")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	require.Error(t, command.Run())
	require.Empty(t, stdout.String())
	require.Contains(t, stderr.String(), tokenPath)
}

func TestWorkspaceGitCredentialsStayProcessScoped(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	owner := devcontainer.HostUser{UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()), Home: t.TempDir()}
	git := func(arguments ...string) string {
		t.Helper()
		command := exec.CommandContext(t.Context(), "git", append([]string{"-C", directory}, arguments...)...)
		command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + owner.Home, "GIT_CONFIG_NOSYSTEM=1"}
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		return strings.TrimSpace(string(output))
	}
	git("init")
	git("-c", "user.name=Developer", "-c", "user.email=developer@example.com", "commit", "--allow-empty", "-m", "initial")
	commit := git("rev-parse", "HEAD")
	git("remote", "add", "origin", directory)
	trust := runtimeTrust{giteaURL: "https://gitea.example.com/root", caBundlePath: "/runtime/trust.pem"}
	helperKey := "credential." + trust.giteaURL + ".helper"
	legacyHelper := `!f() { while IFS= read -r line; do [ -n "$line" ] || break; done; printf 'username=codespace\npassword=%s\n\n' "$(cat /run/codespace/gitea-token)"; }; f`
	git("config", "--add", helperKey, legacyHelper)
	git("config", "--add", helperKey, "user-helper")
	git("config", "core.sshCommand", runtimeplatform.GitSSHCommand(runtimeGitDirectory))
	for range 2 {
		require.NoError(t, removeRuntimeGitOverrides(t.Context(), owner, directory, trust.giteaURL))
		require.Equal(t, "user-helper", git("config", "--get-all", helperKey))
	}
	command := exec.CommandContext(t.Context(), "git", "-C", directory, "config", "--local", "--get", "core.sshCommand")
	require.Error(t, command.Run())
	git("config", "core.sshCommand", "user-ssh")
	require.NoError(t, removeRuntimeGitOverrides(t.Context(), owner, directory, trust.giteaURL))
	require.Equal(t, "user-ssh", git("config", "core.sshCommand"))
	before, err := os.ReadFile(filepath.Join(directory, ".git", "config"))
	require.NoError(t, err)
	for _, lookup := range []struct{ key, url, want string }{
		{"credential.helper", trust.giteaURL + "/owner/repository.git", runtimeplatform.GitCredentialHelper(runtimeGiteaTokenPath)},
		{"http.sslCAInfo", trust.giteaURL + "/owner/repository.git", trust.caBundlePath},
		{"credential.helper", "https://example.com/owner/repository.git", ""},
		{"credential.helper", "https://gitea.example.com/other/repository.git", ""},
	} {
		command := exec.CommandContext(t.Context(), "git", "-C", directory, "config", "--get-urlmatch", lookup.key, lookup.url)
		configureGitCommand(command, owner, trust)
		output, err := command.CombinedOutput()
		if lookup.want == "" {
			require.Error(t, err)
		} else {
			require.NoError(t, err, string(output))
		}
		require.Equal(t, lookup.want, strings.TrimSpace(string(output)))
	}
	require.NoError(t, checkoutRepository(t.Context(), owner, directory, &codespacev1.RepositoryCheckout{CommitSha: commit}, trust, io.Discard, io.Discard))
	after, err := os.ReadFile(filepath.Join(directory, ".git", "config"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	command = exec.CommandContext(t.Context(), "git", "-C", directory, "config", "--get-urlmatch", "credential.helper", trust.giteaURL+"/owner/repository.git")
	command.Env = devcontainer.EnvironmentList(runtimeLocalEnvironment(owner, trust))
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Equal(t, runtimeplatform.GitCredentialHelper(runtimeGiteaTokenPath), strings.TrimSpace(string(output)))
	require.NoError(t, os.RemoveAll(filepath.Join(directory, ".git")))
	require.NoError(t, removeRuntimeGitOverrides(t.Context(), owner, directory, trust.giteaURL))
}

func TestRepositoryCloneEndpoint(t *testing.T) {
	tests := []struct {
		url      string
		protocol string
		endpoint string
	}{
		{url: "https://gitea.example.com:8443/owner/repository.git", protocol: "HTTPS", endpoint: "gitea.example.com:8443"},
		{url: "ssh://git@gitea.example.com:2222/owner/repository.git", protocol: "SSH", endpoint: "gitea.example.com:2222"},
		{url: "git@gitea.example.com:owner/repository.git", protocol: "SSH", endpoint: "gitea.example.com"},
	}
	for _, test := range tests {
		protocol, endpoint := repositoryCloneEndpoint(test.url)
		require.Equal(t, test.protocol, protocol)
		require.Equal(t, test.endpoint, endpoint)
	}
}

func TestRepositoryWorkspace(t *testing.T) {
	tests := []struct {
		name      string
		fullName  string
		wantError bool
	}{
		{name: "ordinary", fullName: "owner/box0"},
		{name: "backslash", fullName: "owner/repo\\name", wantError: true},
		{name: "nul", fullName: "owner/repo\x00name", wantError: true},
		{name: "missing owner", fullName: "/repository", wantError: true},
		{name: "missing repository", fullName: "owner/", wantError: true},
		{name: "extra path segment", fullName: "owner/team/repository", wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path, err := repositoryWorkspace(&codespacev1.RepositoryCheckout{FullName: test.fullName})
			if test.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, filepath.Join(workspaceRoot, strings.TrimPrefix(test.fullName, "owner/")), path)
		})
	}
}
