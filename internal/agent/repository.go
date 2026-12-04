// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace/devcontainer"
	"gitea.dev/codespace/internal/runtimeplatform"
)

func repositoryWorkspace(repository *codespacev1.RepositoryCheckout) (string, error) {
	fullName := strings.Trim(strings.TrimSpace(repository.FullName), "/")
	parts := strings.Split(fullName, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(parts[1], "\\\x00") {
		return "", fmt.Errorf("repository full name is invalid")
	}
	return filepath.Join(workspaceRoot, parts[1]), nil
}

func ensureWorkspace(ctx context.Context, operation *codespacev1.OperationPayload, repository *codespacev1.RepositoryCheckout, owner devcontainer.HostUser, trust runtimeTrust, stdout, stderr io.Writer) error {
	target, err := repositoryWorkspace(repository)
	if err != nil {
		return err
	}
	urls := make([]string, 0, len(repository.CloneUrls))
	for _, cloneURL := range repository.CloneUrls {
		if cloneURL = strings.TrimSpace(cloneURL); cloneURL != "" {
			urls = append(urls, cloneURL)
		}
	}
	if len(urls) == 0 {
		return fmt.Errorf("repository clone URL is missing")
	}
	if err := os.MkdirAll(workspaceRoot, 0o755); err != nil {
		return err
	}
	if err := os.Chown(workspaceRoot, int(owner.UID), int(owner.GID)); err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		if err := verifyWorkspace(ctx, owner, target, repository.CommitSha); err != nil {
			return fmt.Errorf("existing workspace: %w", err)
		}
		return removeRuntimeGitOverrides(ctx, owner, target, trust.giteaURL)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var failures []error
	temporary := filepath.Join(workspaceRoot, fmt.Sprintf(".create-%d", operation.CodespaceId))
	for _, cloneURL := range urls {
		if err := os.RemoveAll(temporary); err != nil {
			return err
		}
		if err := runGit(ctx, owner, "", trust, stdout, stderr, "clone", "--no-checkout", cloneURL, temporary); err != nil {
			protocol, endpoint := repositoryCloneEndpoint(cloneURL)
			failures = append(failures, fmt.Errorf("clone through %s %s: %w", protocol, endpoint, err))
			continue
		}
		if err := checkoutRepository(ctx, owner, temporary, repository, trust, stdout, stderr); err != nil {
			failures = append(failures, err)
			_ = os.RemoveAll(temporary)
			continue
		}
		if err := os.Rename(temporary, target); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("clone repository: %w", errors.Join(failures...))
}

func repositoryCloneEndpoint(cloneURL string) (string, string) {
	parsed, err := url.Parse(cloneURL)
	if err == nil && parsed.Scheme != "" && parsed.Host != "" {
		return strings.ToUpper(parsed.Scheme), parsed.Host
	}
	host, _, found := strings.Cut(cloneURL, ":")
	if !found {
		host = cloneURL
	}
	if _, value, found := strings.Cut(host, "@"); found {
		host = value
	}
	return "SSH", host
}

func removeRuntimeGitOverrides(ctx context.Context, owner devcontainer.HostUser, directory, giteaURL string) error {
	if _, err := os.Stat(filepath.Join(directory, ".git")); errors.Is(err, os.ErrNotExist) {
		return nil // A user may remove the repository metadata before stopping.
	} else if err != nil {
		return err
	}
	// Only remove the exact entries previously written by the Runtime, leaving
	// repository-specific credentials and SSH settings under the user's control.
	entries := [][2]string{
		{"credential." + giteaURL + ".helper", `!f() { while IFS= read -r line; do [ -n "$line" ] || break; done; printf 'username=codespace\npassword=%s\n\n' "$(cat ` + runtimeGiteaTokenPath + `)"; }; f`},
		{"core.sshCommand", runtimeplatform.GitSSHCommand(runtimeGitDirectory)},
	}
	for _, entry := range entries {
		command := exec.CommandContext(ctx, "git", "-C", directory, "config", "--local", "--fixed-value", "--unset-all", entry[0], entry[1])
		configureGitCommand(command, owner, runtimeTrust{})
		if output, err := command.CombinedOutput(); err != nil {
			var exitError *exec.ExitError
			if errors.As(err, &exitError) && exitError.ExitCode() == 5 {
				continue // The platform entry is not present.
			}
			return fmt.Errorf("clear workspace runtime Git configuration: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	return nil
}

func verifyWorkspace(ctx context.Context, owner devcontainer.HostUser, directory, commit string) error {
	command := exec.CommandContext(ctx, "git", "-C", directory, "rev-parse", "HEAD")
	configureGitCommand(command, owner, runtimeTrust{})
	output, err := command.Output()
	if err != nil || strings.TrimSpace(string(output)) != strings.ToLower(commit) {
		return fmt.Errorf("workspace commit does not match create input")
	}
	return nil
}

func checkoutRepository(ctx context.Context, owner devcontainer.HostUser, directory string, repository *codespacev1.RepositoryCheckout, trust runtimeTrust, stdout, stderr io.Writer) error {
	ref, commit := strings.TrimSpace(repository.StartRef), strings.ToLower(repository.CommitSha)
	run := func(arguments ...string) error {
		return runGit(ctx, owner, directory, trust, stdout, stderr, arguments...)
	}
	switch {
	case strings.HasPrefix(ref, "refs/heads/"):
		branch := strings.TrimPrefix(ref, "refs/heads/")
		if branch == "" || strings.ContainsAny(branch, " ~^:?*[\\") {
			return fmt.Errorf("repository branch is invalid")
		}
		if err := run("fetch", "origin", "+"+ref+":refs/remotes/origin/"+branch, "--prune"); err != nil {
			return err
		}
		if err := run("checkout", "-B", branch, commit); err != nil {
			return err
		}
		if err := run("branch", "--set-upstream-to=origin/"+branch, branch); err != nil {
			return err
		}
	case strings.HasPrefix(ref, "refs/tags/"), strings.HasPrefix(ref, "refs/pull/") && strings.HasSuffix(ref, "/head"):
		if err := run("fetch", "origin", ref, "--prune"); err != nil {
			return err
		}
		if err := run("checkout", "--detach", commit); err != nil {
			return err
		}
	case ref == "":
		if err := run("fetch", "--all", "--tags", "--prune"); err != nil {
			return err
		}
		if err := run("checkout", "--detach", commit); err != nil {
			return err
		}
	default:
		return fmt.Errorf("repository start ref is invalid")
	}
	return verifyWorkspace(ctx, owner, directory, commit)
}

func runGit(ctx context.Context, owner devcontainer.HostUser, directory string, trust runtimeTrust, stdout, stderr io.Writer, arguments ...string) error {
	operation := arguments[0]
	if directory != "" {
		arguments = append([]string{"-C", directory}, arguments...)
	}
	command := exec.CommandContext(ctx, "git", arguments...)
	configureGitCommand(command, owner, trust)
	command.Stdout, command.Stderr = stdout, stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("git %s failed: %w", operation, err)
	}
	return nil
}

func configureGitCommand(command *exec.Cmd, owner devcontainer.HostUser, trust runtimeTrust) {
	if owner.UID != uint32(os.Geteuid()) || owner.GID != uint32(os.Getegid()) {
		command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: owner.UID, Gid: owner.GID}}
	}
	command.Env = append(os.Environ(), "HOME="+owner.Home)
	command.Env = append(command.Env, devcontainer.EnvironmentList(trust.gitAccessEnvironment())...)
}

func (t runtimeTrust) gitAccessEnvironment() map[string]string {
	if t.giteaURL == "" {
		return nil
	}
	// URL-scoped helpers can accompany every Git operation, including SSH and
	// initializeCommand, without granting credentials to other HTTP origins.
	environment := map[string]string{
		"GIT_CONFIG_COUNT":   "2",
		"GIT_CONFIG_KEY_0":   "credential." + t.giteaURL + ".helper",
		"GIT_CONFIG_VALUE_0": "",
		"GIT_CONFIG_KEY_1":   "credential." + t.giteaURL + ".helper",
		"GIT_CONFIG_VALUE_1": runtimeplatform.GitCredentialHelper(runtimeGiteaTokenPath),
		"GIT_SSH_COMMAND":    runtimeplatform.GitSSHCommand(runtimeGitDirectory),
	}
	if strings.HasPrefix(t.giteaURL, "https://") {
		environment["GIT_CONFIG_COUNT"] = "3"
		environment["GIT_CONFIG_KEY_2"] = "http." + t.giteaURL + "/.sslCAInfo"
		environment["GIT_CONFIG_VALUE_2"] = t.caBundlePath
	}
	return environment
}
