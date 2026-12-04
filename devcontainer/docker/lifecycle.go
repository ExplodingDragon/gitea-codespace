// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"

	"gitea.dev/codespace/devcontainer"
)

func (e *Engine) initializeContainer(ctx context.Context, environment *devcontainer.State, secrets map[string]string, prepareLifecycle PrepareLifecycleFunc, runLifecycle RunLifecycleFunc, ready ReadyFunc) error {
	inspectResult, err := e.client.ContainerInspect(ctx, environment.PrimaryContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect Dev Container: %w", err)
	}
	inspect := inspectResult.Container
	if environment.RemoteUser == "" {
		environment.RemoteUser = strings.TrimSpace(inspect.Config.User)
		if environment.RemoteUser == "" {
			environment.RemoteUser = "root"
		}
	}
	if err := e.refreshRemoteEnvironment(ctx, environment); err != nil {
		return err
	}
	if prepareLifecycle != nil {
		if err := prepareLifecycle(ctx, e, environment); err != nil {
			return fmt.Errorf("prepare Dev Container lifecycle: %w", err)
		}
	}
	emitReady := func(stage devcontainer.LifecycleStage) error {
		if ready != nil && environment.Configuration.WaitFor == stage {
			return ready(environment, stage)
		}
		return nil
	}
	if err := emitReady(devcontainer.LifecycleStageInitialize); err != nil {
		return err
	}
	commands := []struct {
		name     devcontainer.LifecycleStage
		commands []devcontainer.Command
	}{
		{name: devcontainer.LifecycleStageOnCreate, commands: environment.LifecycleCommands.OnCreate},
		{name: devcontainer.LifecycleStageUpdateContent, commands: environment.LifecycleCommands.UpdateContent},
		{name: devcontainer.LifecycleStagePostCreate, commands: environment.LifecycleCommands.PostCreate},
		{name: devcontainer.LifecycleStagePostStart, commands: environment.LifecycleCommands.PostStart},
	}
	for _, item := range commands {
		if err := e.executeLifecycleStage(ctx, environment, item.name, item.commands, secrets, runLifecycle); err != nil {
			return err
		}
		if err := emitReady(item.name); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) refreshRemoteEnvironment(ctx context.Context, environment *devcontainer.State) error {
	remoteEnv, err := e.probeRemoteEnvironment(ctx, environment)
	if err != nil {
		return err
	}
	for name, value := range environment.Configuration.RemoteEnv {
		if value == nil {
			delete(remoteEnv, name)
		} else {
			remoteEnv[name] = *value
		}
	}
	environment.RemoteEnvironment = remoteEnv
	return nil
}

// Start resumes an existing environment and runs postStartCommand.
func (e *Engine) Start(ctx context.Context, environment *devcontainer.State, hostUser devcontainer.HostUser, localEnvironment, secrets map[string]string, prepare PrepareLifecycleFunc, runLifecycle RunLifecycleFunc, ready ReadyFunc) (*devcontainer.State, error) {
	if err := environment.Validate(); err != nil {
		return nil, err
	}
	if err := runLifecycleStage(ctx, runLifecycle, devcontainer.LifecycleStageInitialize, environment.Configuration.InitializeCommand, func(ctx context.Context) error {
		return runInitializeCommand(ctx, environment.Configuration.InitializeCommand, hostUser, environment.Workspace, localEnvironment, e.stdout, e.stderr)
	}); err != nil {
		return nil, fmt.Errorf("run initializeCommand: %w", err)
	}
	_, _ = fmt.Fprintln(e.stdout, "[INFO] [container] Resuming Dev Container environment")
	if environment.ComposeProject != "" {
		if err := e.compose.Start(ctx, environment.ComposeProject, api.StartOptions{Wait: true, WaitTimeout: 2 * time.Minute}); err != nil {
			return nil, fmt.Errorf("resume Docker Compose Dev Container: %w", err)
		}
	} else {
		ids := append(slices.Clone(environment.RelatedContainerIDs), environment.PrimaryContainerID)
		for _, id := range ids {
			running, err := e.ContainerRunning(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("inspect Dev Container %s: %w", id, err)
			}
			if !running {
				if _, err := e.client.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
					return nil, fmt.Errorf("resume Dev Container %s: %w", id, err)
				}
			}
		}
	}
	if err := e.refreshRemoteEnvironment(ctx, environment); err != nil {
		return nil, err
	}
	if prepare != nil {
		if err := prepare(ctx, e, environment); err != nil {
			return nil, err
		}
	}
	if ready != nil && environment.Configuration.WaitFor != devcontainer.LifecycleStagePostStart {
		if err := ready(environment, devcontainer.LifecycleStageInitialize); err != nil {
			return nil, err
		}
	}
	if err := e.executeLifecycleStage(ctx, environment, devcontainer.LifecycleStagePostStart, environment.LifecycleCommands.PostStart, secrets, runLifecycle); err != nil {
		return nil, err
	}
	if ready != nil && environment.Configuration.WaitFor == devcontainer.LifecycleStagePostStart {
		if err := ready(environment, devcontainer.LifecycleStagePostStart); err != nil {
			return nil, err
		}
	}
	return e.Inspect(ctx, environment)
}

// ContainerRunning reports whether a container currently has a running process.
func (e *Engine) ContainerRunning(ctx context.Context, containerID string) (bool, error) {
	inspectResult, err := e.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return false, err
	}
	inspect := inspectResult.Container
	return inspect.State != nil && inspect.State.Running, nil
}

// Stop stops all resources belonging to an environment without deleting them.
func (e *Engine) Stop(ctx context.Context, environment *devcontainer.State) (*devcontainer.State, error) {
	if err := environment.Validate(); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintln(e.stdout, "[INFO] [container] Stopping Dev Container environment")
	timeout := 20 * time.Second
	if environment.ComposeProject != "" {
		if err := e.compose.Stop(ctx, environment.ComposeProject, api.StopOptions{Timeout: &timeout}); err != nil {
			return nil, fmt.Errorf("stop Docker Compose Dev Container: %w", err)
		}
		return environment, nil
	}
	timeoutSeconds := int(timeout.Seconds())
	for _, id := range environmentContainerIDs(environment) {
		if _, err := e.client.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeoutSeconds}); err != nil && !cerrdefs.IsNotFound(err) {
			return nil, fmt.Errorf("stop Dev Container %s: %w", id, err)
		}
	}
	return environment, nil
}

// Inspect verifies resource identity and requires the primary container to be running.
func (e *Engine) Inspect(ctx context.Context, environment *devcontainer.State) (*devcontainer.State, error) {
	for _, id := range environmentContainerIDs(environment) {
		inspectResult, err := e.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspect Dev Container %s: %w", id, err)
		}
		inspect := inspectResult.Container
		if id == environment.PrimaryContainerID && !inspect.State.Running {
			return nil, fmt.Errorf("dev container %s is not running", id)
		}
		if inspect.Config.Labels[labelOwnerID] != environment.OwnerID || inspect.Config.Labels[labelEnvironmentID] != environment.ID {
			return nil, fmt.Errorf("dev container %s identity does not match runtime state", id)
		}
	}
	return environment, nil
}

// Delete removes all resources belonging to an environment.
func (e *Engine) Delete(ctx context.Context, environment *devcontainer.State) error {
	var result error
	if environment.ComposeProject != "" {
		result = errors.Join(result, e.downComposeProject(ctx, environment.ComposeProject))
	}
	for _, id := range environmentContainerIDs(environment) {
		if id == "" {
			continue
		}
		if _, err := e.client.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func environmentContainerIDs(environment *devcontainer.State) []string {
	return append([]string{environment.PrimaryContainerID}, environment.RelatedContainerIDs...)
}
