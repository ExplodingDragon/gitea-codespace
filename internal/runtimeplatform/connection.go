// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runtimeplatform

import "gitea.dev/codespace/internal/runtimeendpoint"

const SSHUserPrefix = "cs-"

var ConnectionEnvironmentNames = [...]string{"CODESPACE_SSH_HOST", "CODESPACE_SSH_PORT", "CODESPACE_SSH_USER", runtimeendpoint.WebURLEnvironment}
