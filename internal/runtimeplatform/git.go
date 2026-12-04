// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runtimeplatform

import "strings"

// GitCredentialHelper reads the current token only when Git requests credentials.
func GitCredentialHelper(tokenPath string) string {
	quotedPath := "'" + strings.ReplaceAll(tokenPath, "'", "'\\''") + "'"
	return `!f() { while IFS= read -r line; do [ -n "$line" ] || break; done; [ "$1" = get ] || return 0; token=$(cat ` + quotedPath + `) || return 1; [ -n "$token" ] || return 1; printf 'username=codespace\npassword=%s\n\n' "$token"; }; f`
}

// GitSSHCommand uses the platform key and the verified server host keys.
func GitSSHCommand(directory string) string {
	return "ssh -i " + directory + "/id -o IdentitiesOnly=yes -o UserKnownHostsFile=" + directory + "/known_hosts -o StrictHostKeyChecking=yes"
}
