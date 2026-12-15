// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"testing"

	"gitea.dev/codespace/devcontainer"
	"gitea.dev/codespace/internal/runtimeplatform"
	"github.com/stretchr/testify/require"
)

func TestRuntimeLocalEnvironment(t *testing.T) {
	t.Setenv("PATH", "/usr/local/bin:/usr/bin")
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("SSL_CERT_FILE", "/trust/roots.pem")
	t.Setenv("NODE_EXTRA_CA_CERTS", "/trust/extra.pem")
	t.Setenv("CODESPACE_PRIVATE_TOKEN", "secret")
	for _, name := range devcontainer.ProxyVariableNames() {
		t.Setenv(name, "")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	t.Setenv("NO_PROXY", ".svc")

	environment := runtimeLocalEnvironment(devcontainer.HostUser{Name: "developer", Home: "/home/developer"}, runtimeTrust{giteaURL: "http://gitea.example.com"})
	require.Equal(t, map[string]string{
		"HOME": "/home/developer", "LOGNAME": "developer", "USER": "developer",
		"PATH": "/usr/local/bin:/usr/bin", "SHELL": "/bin/bash",
		"SSL_CERT_FILE": "/trust/roots.pem", "NODE_EXTRA_CA_CERTS": "/trust/extra.pem",
		"HTTPS_PROXY": "http://proxy.example:3128", "NO_PROXY": ".svc",
		"GIT_CONFIG_COUNT": "2",
		"GIT_CONFIG_KEY_0": "credential.http://gitea.example.com.helper", "GIT_CONFIG_VALUE_0": "",
		"GIT_CONFIG_KEY_1": "credential.http://gitea.example.com.helper", "GIT_CONFIG_VALUE_1": runtimeplatform.GitCredentialHelper(runtimeGiteaTokenPath),
		"GIT_SSH_COMMAND": runtimeplatform.GitSSHCommand(runtimeGitDirectory),
	}, environment)
}
