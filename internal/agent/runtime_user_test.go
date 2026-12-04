// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"testing"

	"gitea.dev/codespace/devcontainer"
	"gitea.dev/codespace/internal/runtimeplatform"
	"github.com/stretchr/testify/require"
)

func TestRuntimeLocalEnvironmentExcludesProcessSecrets(t *testing.T) {
	t.Setenv("PATH", "/usr/local/bin:/usr/bin")
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("CODESPACE_PRIVATE_TOKEN", "secret")
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	t.Setenv("NO_PROXY", ".svc")

	environment := runtimeLocalEnvironment(devcontainer.HostUser{Name: "developer", Home: "/home/developer"}, runtimeTrust{giteaURL: "http://gitea.example.com"})
	require.Equal(t, map[string]string{
		"HOME": "/home/developer", "LOGNAME": "developer", "USER": "developer",
		"PATH": "/usr/local/bin:/usr/bin", "SHELL": "/bin/bash",
		"HTTPS_PROXY": "http://proxy.example:3128", "NO_PROXY": ".svc",
		"GIT_CONFIG_COUNT": "2",
		"GIT_CONFIG_KEY_0": "credential.http://gitea.example.com.helper", "GIT_CONFIG_VALUE_0": "",
		"GIT_CONFIG_KEY_1": "credential.http://gitea.example.com.helper", "GIT_CONFIG_VALUE_1": runtimeplatform.GitCredentialHelper(runtimeGiteaTokenPath),
		"GIT_SSH_COMMAND": runtimeplatform.GitSSHCommand(runtimeGitDirectory),
	}, environment)
}
