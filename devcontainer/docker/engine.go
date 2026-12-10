// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/command/commands"
	"github.com/docker/cli/cli/flags"
	"github.com/docker/compose/v5/pkg/api"
	compose "github.com/docker/compose/v5/pkg/compose"
	"github.com/docker/go-connections/nat"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"

	"gitea.dev/codespace/devcontainer"
	"gitea.dev/codespace/internal/cgroup"
)

const (
	labelOwnerID       = "devcontainer.owner_id"
	labelEnvironmentID = "devcontainer.environment_id"
	labelMetadata      = "devcontainer.metadata"
)

// Engine creates and controls one complete Dev Container environment.
type Engine struct {
	// BeforeContainerStart prepares runtime-only files before the container's
	// first process starts, including Docker CLI and Compose starts.
	BeforeContainerStart func(context.Context, client.APIClient, string) error
	cli                  *command.DockerCli
	client               client.APIClient
	compose              api.Compose
	stdout               io.Writer
	stderr               io.Writer
	platform             *ocispec.Platform
	hostCgroup           *cgroup.Reader
}

// PrepareLifecycleFunc prepares caller-specific state after the remote user and
// environment are known and before the first in-container lifecycle command.
type PrepareLifecycleFunc func(context.Context, *Engine, *devcontainer.State) error

// ImageCustomization describes the final image layer requested by a caller.
// The callback writes a Dockerfile and any required assets into ContextDir.
type ImageCustomization struct {
	ContextDir    string
	BaseImage     string
	ContainerUser string
}

// CustomizeImageFunc writes caller-owned image contents into a temporary
// Docker build context managed by the Engine.
type CustomizeImageFunc func(ImageCustomization) error

// ReadyFunc reports the first lifecycle stage selected by waitFor.
type ReadyFunc func(*devcontainer.State, devcontainer.LifecycleStage) error

// RunLifecycleFunc durably executes one lifecycle stage. Callers may leave it
// nil when no external journal is used.
type RunLifecycleFunc func(context.Context, devcontainer.LifecycleStage, func(context.Context) error) error

// MutateContainerCreateFunc applies platform-owned settings after Docker CLI
// and Compose parsing have produced the final container create request.
type MutateContainerCreateFunc func(*container.Config, *container.HostConfig) error

// CreateOptions contains caller identity, configuration input, and integration hooks.
type CreateOptions struct {
	Debug           bool
	OwnerID         string
	Workspace       string
	Source          devcontainer.Source
	AllowedPathRoot string
	HostUser        devcontainer.HostUser
	// HostCgroup identifies the caller's resource boundary when it manages
	// nested containers outside the current process's immediate cgroup.
	HostCgroup          *cgroup.Reader
	LocalEnvironment    map[string]string
	PlatformEnvironment map[string]string
	Secrets             map[string]string
	InjectedFeatures    []devcontainer.InjectedFeature
	AdditionalMounts    []devcontainer.Mount
	ContainerEnv        map[string]string
	Labels              map[string]string
	PlatformDevices     PlatformDevices
	FrozenLockfile      bool
	Cache               devcontainer.CacheOptions
	// MutateConfiguration applies caller-owned policy to the loaded repository
	// configuration before validation of cache options or any Docker operations.
	MutateConfiguration func(*devcontainer.ResolvedConfiguration) error
	CustomizeImage      CustomizeImageFunc
	PrepareLifecycle    PrepareLifecycleFunc
	RunLifecycle        RunLifecycleFunc
	Ready               ReadyFunc
	MutateContainer     MutateContainerCreateFunc
}

// PlatformDevices contains the device access selected by the environment
// template. It is applied only to the primary Dev Container.
type PlatformDevices struct {
	CDI          []string
	Capabilities []string
	ProvidesGPU  bool
}

func appendUniqueCapabilities(base []string, additions ...[]string) []string {
	result := slices.Clone(base)
	seen := make(map[string]struct{}, len(base))
	for _, capability := range base {
		seen[capability] = struct{}{}
	}
	for _, values := range additions {
		for _, capability := range values {
			if _, exists := seen[capability]; exists {
				continue
			}
			result = append(result, capability)
			seen[capability] = struct{}{}
		}
	}
	return result
}

// New connects an Engine to the Docker endpoint selected by the standard Docker client configuration.
func New(ctx context.Context, stdout, stderr io.Writer) (_ *Engine, returnErr error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	cli, err := command.NewDockerCli(
		command.WithBaseContext(ctx),
		command.WithInputStream(io.NopCloser(strings.NewReader(""))),
		command.WithOutputStream(stdout),
		command.WithErrorStream(stderr),
	)
	if err != nil {
		return nil, fmt.Errorf("create Docker client: %w", err)
	}
	if err := cli.Initialize(flags.NewClientOptions()); err != nil {
		return nil, fmt.Errorf("initialize Docker client: %w", err)
	}
	dockerClient := cli.Client()
	defer func() {
		if returnErr != nil {
			_ = dockerClient.Close()
		}
	}()
	version, err := dockerClient.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspect Docker server: %w", err)
	}
	if strings.TrimSpace(version.Os) == "" || strings.TrimSpace(version.Arch) == "" {
		return nil, fmt.Errorf("docker server platform is incomplete")
	}
	engine := &Engine{
		cli:      cli,
		stdout:   stdout,
		stderr:   stderr,
		platform: &ocispec.Platform{OS: version.Os, Architecture: version.Arch},
	}
	engine.client = &startingAPIClient{APIClient: dockerClient, engine: engine}
	if err := command.WithAPIClient(engine.client)(cli); err != nil {
		return nil, err
	}
	engine.compose, err = compose.NewComposeService(cli, compose.WithPrompt(func(string, bool) (bool, error) { return true, nil }))
	if err != nil {
		return nil, fmt.Errorf("create Compose service: %w", err)
	}
	return engine, nil
}

type startingAPIClient struct {
	client.APIClient
	engine *Engine
}

func (c *startingAPIClient) ContainerStart(ctx context.Context, id string, options client.ContainerStartOptions) (client.ContainerStartResult, error) {
	if prepare := c.engine.BeforeContainerStart; prepare != nil {
		if err := prepare(ctx, c.APIClient, id); err != nil {
			return client.ContainerStartResult{}, fmt.Errorf("prepare container %s before start: %w", id, err)
		}
	}
	return c.APIClient.ContainerStart(ctx, id, options)
}

// Close releases the Docker client connection.
func (e *Engine) Close() error {
	return e.client.Close()
}

// ContainerProcess returns the live process and IPC mode needed by
// platform-owned namespace preparation.
func (e *Engine) ContainerProcess(ctx context.Context, containerID string) (int, string, error) {
	inspectResult, err := e.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return 0, "", err
	}
	inspect := inspectResult.Container
	if inspect.State == nil || inspect.State.Pid <= 0 || inspect.HostConfig == nil {
		return 0, "", fmt.Errorf("dev container process is not running")
	}
	return inspect.State.Pid, string(inspect.HostConfig.IpcMode), nil
}

// Create resolves configuration, creates resources, and completes the first lifecycle.
func (e *Engine) Create(ctx context.Context, options CreateOptions) (_ *devcontainer.State, returnErr error) {
	if strings.TrimSpace(options.OwnerID) == "" {
		return nil, fmt.Errorf("dev container owner ID is empty")
	}
	e.hostCgroup = options.HostCgroup
	_, _ = fmt.Fprintln(e.stdout, "[INFO] [container] Resolving Dev Container configuration")
	environmentID := devContainerID(options.OwnerID)
	resolved, err := devcontainer.Load(devcontainer.LoadOptions{
		Workspace:       options.Workspace,
		Source:          options.Source,
		LocalEnv:        options.LocalEnvironment,
		ID:              environmentID,
		AllowedPathRoot: options.AllowedPathRoot,
	})
	if err != nil {
		return nil, err
	}
	resolved.Cache = options.Cache
	if options.MutateConfiguration != nil {
		if err := options.MutateConfiguration(resolved); err != nil {
			return nil, err
		}
	}
	if err := validateCacheOptions(resolved.Cache); err != nil {
		return nil, err
	}
	composeProject := ""
	if len(resolved.DockerComposeFile) > 0 {
		composeProject = composeProjectName(options.OwnerID)
	}
	if err := e.cleanupIncompleteCreate(ctx, options.OwnerID, composeProject); err != nil {
		return nil, fmt.Errorf("clean incomplete Dev Container environment: %w", err)
	}
	if err := mergeInjectedFeatures(resolved, options.InjectedFeatures); err != nil {
		return nil, err
	}
	resolved.FrozenLockfile = options.FrozenLockfile
	resolved.Configuration = devcontainer.Merge(resolved.Configuration, devcontainer.Configuration{Mounts: options.AdditionalMounts, ContainerEnv: options.ContainerEnv})
	if err := e.checkHostRequirements(resolved.HostRequirements, resolved.Workspace); err != nil {
		return nil, err
	}
	if err := runLifecycleStage(ctx, options.RunLifecycle, devcontainer.LifecycleStageInitialize, resolved.InitializeCommand, func(ctx context.Context) error {
		return runInitializeCommand(ctx, resolved.InitializeCommand, options.HostUser, resolved.Workspace, options.LocalEnvironment, e.stdout, e.stderr)
	}); err != nil {
		return nil, fmt.Errorf("run initializeCommand: %w", err)
	}

	workspaceFolder := resolved.WorkspaceFolder
	if workspaceFolder == "" {
		if len(resolved.DockerComposeFile) > 0 {
			workspaceFolder = "/"
		} else {
			workspaceFolder = path.Join(devcontainer.DefaultWorkspaceFolder, filepath.Base(resolved.Workspace))
		}
	}
	workspaceFolder = path.Clean(workspaceFolder)
	if !devcontainer.IsValidWorkspaceFolder(workspaceFolder) {
		return nil, fmt.Errorf("dev container workspaceFolder must be a canonical absolute container path")
	}
	resolved.WorkspaceFolder = workspaceFolder
	labels := maps.Clone(options.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[labelOwnerID] = options.OwnerID
	labels[labelEnvironmentID] = environmentID

	// All creation paths share cleanup, including resources created before an
	// error prevents us from constructing the complete environment state.
	defer func() {
		if returnErr == nil {
			return
		}
		if options.Debug {
			e.WriteDiagnostics(ctx, options.OwnerID)
		}
		// Cancellation hands shutdown to the Runtime owner. Ordinary failures
		// still remove partial resources while this operation remains active.
		cleanupCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := e.cleanupIncompleteCreate(cleanupCtx, options.OwnerID, composeProject); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("clean failed Dev Container creation: %w", err))
		}
	}()

	var primaryID string
	var related []string
	var featureDigests map[string]string
	var primaryService string
	var composeContainers map[string]string
	if len(resolved.DockerComposeFile) > 0 {
		primaryService = resolved.Service
		primaryID, related, composeContainers, featureDigests, err = e.createCompose(ctx, resolved, composeProject, labels, options.HostUser, options.PlatformEnvironment, options.PlatformDevices, options.CustomizeImage, options.MutateContainer)
	} else {
		primaryID, featureDigests, err = e.createContainer(ctx, resolved, workspaceFolder, labels, options.HostUser, options.PlatformEnvironment, options.PlatformDevices, options.CustomizeImage, options.MutateContainer)
	}
	if err != nil {
		return nil, err
	}
	stateConfiguration := resolved.Configuration
	stateConfiguration.OnCreateCommand = devcontainer.Command{}
	stateConfiguration.UpdateContentCommand = devcontainer.Command{}
	stateConfiguration.PostCreateCommand = devcontainer.Command{}
	stateConfiguration.PostStartCommand = devcontainer.Command{}
	stateConfiguration.PostAttachCommand = devcontainer.Command{}
	environment := &devcontainer.State{
		Version:             devcontainer.StateFormatVersion,
		ID:                  environmentID,
		OwnerID:             options.OwnerID,
		ConfigurationPath:   resolved.ConfigurationPath,
		ConfigurationSHA256: resolved.ContentSHA256,
		Configuration:       stateConfiguration,
		Workspace:           resolved.Workspace,
		WorkspaceFolder:     workspaceFolder,
		ComposeProject:      composeProject,
		PrimaryService:      primaryService,
		ComposeContainers:   composeContainers,
		PrimaryContainerID:  primaryID,
		RelatedContainerIDs: related,
		RemoteUser:          strings.TrimSpace(resolved.RemoteUser),
		RemoteWorkdir:       workspaceFolder,
		RemoteEnvironment:   map[string]string{},
		FeatureDigests:      featureDigests,
		LifecycleCommands:   resolved.LifecycleCommands,
	}
	if err := environment.Validate(); err != nil {
		return nil, err
	}
	if err := e.initializeContainer(ctx, environment, options.Secrets, options.PrepareLifecycle, options.RunLifecycle, options.Ready); err != nil {
		return nil, err
	}
	return environment, nil
}

func devContainerID(ownerID string) string {
	digest := sha256.Sum256([]byte(ownerID))
	return hex.EncodeToString(digest[:])
}

func mergeInjectedFeatures(resolved *devcontainer.ResolvedConfiguration, injected []devcontainer.InjectedFeature) error {
	repositoryFeatures := make(map[string]string, len(resolved.Features))
	repositoryFeatureIdentities := make(map[string][]string, len(resolved.Features))
	for reference := range resolved.Features {
		canonicalReference := strings.ToLower(strings.TrimSpace(reference))
		if existing := repositoryFeatures[canonicalReference]; existing != "" {
			return fmt.Errorf("repository Dev Container Features %s and %s differ only by case", existing, reference)
		}
		repositoryFeatures[canonicalReference] = reference
		if identity, err := featureReferenceID(reference); err == nil {
			repositoryFeatureIdentities[identity] = append(repositoryFeatureIdentities[identity], reference)
		}
	}
	resolved.PlatformFeatureReferences = map[string]struct{}{}
	resolved.InstallOnlyFeatures = map[string]struct{}{}
	for _, feature := range injected {
		reference := strings.TrimSpace(feature.Reference)
		canonicalReference := strings.ToLower(reference)
		origin := strings.TrimSpace(feature.Origin)
		if reference == "" || origin == "" {
			return fmt.Errorf("injected Dev Container Feature identity is incomplete")
		}
		featureOptions, err := json.Marshal(feature.Options)
		if err != nil {
			return fmt.Errorf("encode %s Feature %s options: %w", origin, reference, err)
		}
		repositoryReference, repositoryOwned := repositoryFeatures[canonicalReference]
		if identity, parseErr := featureReferenceID(reference); parseErr == nil {
			existing := repositoryFeatureIdentities[identity]
			if len(existing) > 1 || (len(existing) == 1 && !strings.EqualFold(existing[0], reference)) {
				slices.Sort(existing)
				return fmt.Errorf("repository Dev Container Feature %s conflicts with injected Feature %s from %s because they select different versions of the same Feature", strings.Join(existing, ", "), reference, origin)
			}
		}
		if repositoryOwned {
			reference = repositoryReference
		}
		if existing, ok := resolved.Features[reference]; ok {
			featureOptions, err = mergeFeatureOptions(existing, featureOptions)
			if err != nil {
				return fmt.Errorf("merge dev container feature %s from repository and %s: %w", reference, origin, err)
			}
		}
		if resolved.Features == nil {
			resolved.Features = map[string]json.RawMessage{}
		}
		resolved.Features[reference] = featureOptions
		if !repositoryOwned {
			resolved.PlatformFeatureReferences[canonicalReference] = struct{}{}
		}
		if feature.InstallOnly {
			resolved.InstallOnlyFeatures[reference] = struct{}{}
		}
	}
	return nil
}

func mergeFeatureOptions(base, override json.RawMessage) (json.RawMessage, error) {
	decode := func(raw json.RawMessage) (map[string]json.RawMessage, error) {
		enabled, normalized, err := normalizeFeatureRequest(raw)
		if err != nil {
			return nil, err
		}
		if !enabled {
			return nil, fmt.Errorf("feature is disabled")
		}
		var result map[string]json.RawMessage
		if err := json.Unmarshal(normalized, &result); err != nil {
			return nil, err
		}
		return result, nil
	}
	merged, err := decode(base)
	if err != nil {
		return nil, err
	}
	values, err := decode(override)
	if err != nil {
		return nil, err
	}
	maps.Copy(merged, values)
	return json.Marshal(merged)
}

func (e *Engine) createContainer(ctx context.Context, resolved *devcontainer.ResolvedConfiguration, workspaceFolder string, labels map[string]string, hostUser devcontainer.HostUser, platformEnvironment map[string]string, platformDevices PlatformDevices, customizeImage CustomizeImageFunc, mutate MutateContainerCreateFunc) (string, map[string]string, error) {
	baseImage, err := e.resolveBaseImage(ctx, resolved, platformEnvironment)
	if err != nil {
		return "", nil, err
	}
	imageName, featureDigests, err := e.prepareImage(ctx, baseImage, resolved, hostUser, customizeImage, platformEnvironment)
	if err != nil {
		return "", nil, err
	}
	mounts, err := containerMounts(resolved.Workspace, workspaceFolder, resolved.WorkspaceMount, resolved.Mounts)
	if err != nil {
		return "", nil, err
	}
	useGPU, err := e.resolveGPURequest(ctx, resolved.HostRequirements.GPU, platformDevices.ProvidesGPU)
	if err != nil {
		return "", nil, err
	}
	if platformDevices.ProvidesGPU {
		resolved.RunArgs, err = platformGPUArgs(resolved.RunArgs)
		if err != nil {
			return "", nil, err
		}
	}
	override := resolved.OverrideCommand == nil || *resolved.OverrideCommand
	config := &container.Config{
		Image:      imageName,
		Env:        devcontainer.EnvironmentList(mergePlatformEnvironment(resolved.ContainerEnv, platformEnvironment)),
		Labels:     labels,
		Tty:        true,
		OpenStdin:  true,
		StdinOnce:  false,
		WorkingDir: workspaceFolder,
		User:       resolved.ContainerUser,
	}
	if override || len(resolved.FeatureEntrypoints) > 0 {
		var arguments []string
		if !override {
			inspect, err := e.inspectImage(ctx, imageName)
			if err != nil {
				return "", nil, fmt.Errorf("inspect Dev Container command: %w", err)
			}
			if inspect.Config != nil {
				arguments = append(arguments, inspect.Config.Entrypoint...)
				arguments = append(arguments, inspect.Config.Cmd...)
			}
		}
		config.Entrypoint = []string{"/bin/sh"}
		config.Cmd = append([]string{"-c", containerStartupScript(resolved.FeatureEntrypoints), "-"}, arguments...)
	}
	hostConfig := &container.HostConfig{
		Mounts:      mounts,
		Privileged:  resolved.Privileged,
		CapAdd:      appendUniqueCapabilities(resolved.CapAdd, platformDevices.Capabilities),
		SecurityOpt: slices.Clone(resolved.SecurityOpt),
		Init:        &resolved.Init,
	}
	if len(platformDevices.CDI) > 0 {
		hostConfig.DeviceRequests = append(hostConfig.DeviceRequests, container.DeviceRequest{Driver: "cdi", DeviceIDs: slices.Clone(platformDevices.CDI)})
	}
	if useGPU {
		hostConfig.DeviceRequests = append(hostConfig.DeviceRequests, container.DeviceRequest{Count: -1, Capabilities: [][]string{{"gpu"}}})
	}
	publishSpecs := make([]string, 0, len(resolved.AppPort))
	for _, port := range resolved.AppPort {
		if port.Numeric || port.Number != 0 {
			if port.Number != 0 {
				value := strconv.Itoa(int(port.Number))
				publishSpecs = append(publishSpecs, "127.0.0.1:"+value+":"+value)
			}
		} else if value := strings.TrimSpace(port.Address); value != "" {
			publishSpecs = append(publishSpecs, value)
		}
	}
	_, _ = fmt.Fprintln(e.stdout, "[INFO] [container] Creating and starting Dev Container")
	var containerID string
	if len(resolved.RunArgs) > 0 {
		containerID, err = e.createContainerWithRunArgs(ctx, resolved, config, hostConfig, publishSpecs, mutate)
		if err != nil {
			return "", nil, err
		}
	} else {
		_, portBindings, err := nat.ParsePortSpecs(publishSpecs)
		if err != nil {
			return "", nil, fmt.Errorf("appPort: %w", err)
		}
		config.ExposedPorts = make(network.PortSet, len(portBindings))
		hostConfig.PortBindings = make(network.PortMap, len(portBindings))
		for port, bindings := range portBindings {
			parsed, err := network.ParsePort(string(port))
			if err != nil {
				return "", nil, fmt.Errorf("appPort: %w", err)
			}
			config.ExposedPorts[parsed] = struct{}{}
			for _, binding := range bindings {
				var hostIP netip.Addr
				if binding.HostIP != "" {
					hostIP, err = netip.ParseAddr(binding.HostIP)
					if err != nil {
						return "", nil, fmt.Errorf("appPort host IP: %w", err)
					}
				}
				hostConfig.PortBindings[parsed] = append(hostConfig.PortBindings[parsed], network.PortBinding{HostIP: hostIP, HostPort: binding.HostPort})
			}
		}
		if mutate != nil {
			if err := mutate(config, hostConfig); err != nil {
				return "", nil, err
			}
		}
		response, err := e.client.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config: config, HostConfig: hostConfig, Name: "devcontainer-" + resolved.DevContainerID,
		})
		if err != nil {
			return "", nil, fmt.Errorf("create Dev Container: %w", err)
		}
		containerID = response.ID
	}
	if _, err := e.client.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return "", nil, fmt.Errorf("start Dev Container: %w", err)
	}
	return containerID, featureDigests, nil
}

func platformGPUArgs(arguments []string) ([]string, error) {
	result := make([]string, 0, len(arguments))
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if argument == "--gpus" {
			if index+1 >= len(arguments) || strings.TrimSpace(arguments[index+1]) != "all" {
				return nil, fmt.Errorf("runArgs --gpus must be all when the environment template allocates GPUs")
			}
			index++
			continue
		}
		if strings.HasPrefix(argument, "--gpus=") {
			if strings.TrimSpace(strings.TrimPrefix(argument, "--gpus=")) != "all" {
				return nil, fmt.Errorf("runArgs --gpus must be all when the environment template allocates GPUs")
			}
			continue
		}
		result = append(result, argument)
	}
	return result, nil
}

func (e *Engine) createContainerWithRunArgs(ctx context.Context, resolved *devcontainer.ResolvedConfiguration, config *container.Config, hostConfig *container.HostConfig, publishSpecs []string, mutate MutateContainerCreateFunc) (string, error) {
	arguments, err := dockerCreateArguments(resolved, config, hostConfig, publishSpecs)
	if err != nil {
		return "", err
	}

	var output bytes.Buffer
	cli, err := command.NewDockerCli(
		command.WithBaseContext(ctx),
		command.WithInputStream(io.NopCloser(strings.NewReader(""))),
		command.WithOutputStream(&output),
		command.WithErrorStream(e.stderr),
	)
	if err != nil {
		return "", fmt.Errorf("create Docker command client: %w", err)
	}
	apiClient := e.client
	if mutate != nil {
		apiClient = &mutatingAPIClient{APIClient: apiClient, mutate: mutate}
	}
	if err := cli.Initialize(flags.NewClientOptions(), command.WithAPIClient(apiClient)); err != nil {
		return "", fmt.Errorf("initialize Docker command client: %w", err)
	}
	createCommand := &cobra.Command{Use: "docker"}
	commands.AddCommands(createCommand, cli)
	createCommand.SetArgs(append([]string{"container", "create"}, arguments...))
	createCommand.SetContext(ctx)
	createCommand.SilenceUsage = true
	createCommand.SilenceErrors = true
	if err := createCommand.Execute(); err != nil {
		return "", fmt.Errorf("create Dev Container with runArgs: %w", err)
	}
	containerID := strings.TrimSpace(output.String())
	if containerID == "" {
		return "", errors.New("create Dev Container with runArgs returned no container ID")
	}
	return containerID, nil
}

type mutatingAPIClient struct {
	client.APIClient
	mutate MutateContainerCreateFunc
}

// Close is owned by Engine; temporary Docker CLI and Compose adapters must not
// close the shared API client after one container create.
func (*mutatingAPIClient) Close() error { return nil }

func (c *mutatingAPIClient) ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if err := c.mutate(options.Config, options.HostConfig); err != nil {
		return client.ContainerCreateResult{}, err
	}
	return c.APIClient.ContainerCreate(ctx, options)
}

func dockerCreateArguments(resolved *devcontainer.ResolvedConfiguration, config *container.Config, hostConfig *container.HostConfig, publishSpecs []string) ([]string, error) {
	if slices.ContainsFunc(resolved.RunArgs, func(argument string) bool {
		return argument == "--entrypoint" || strings.HasPrefix(argument, "--entrypoint=")
	}) {
		return nil, fmt.Errorf("runArgs --entrypoint overrides Dev Container Feature startup entrypoints")
	}
	arguments := []string{"--tty", "--interactive"}
	if config.WorkingDir != "" {
		arguments = append(arguments, "--workdir", config.WorkingDir)
	}
	if config.User != "" {
		arguments = append(arguments, "--user", config.User)
	}
	for _, value := range config.Env {
		arguments = append(arguments, "--env", value)
	}
	for _, item := range hostConfig.Mounts {
		value := "type=" + string(item.Type) + ",target=" + item.Target
		if item.Source != "" {
			value += ",source=" + item.Source
		}
		if item.ReadOnly {
			value += ",readonly"
		}
		if item.Consistency != "" {
			value += ",consistency=" + string(item.Consistency)
		}
		if item.BindOptions != nil && item.BindOptions.Propagation != "" {
			value += ",bind-propagation=" + string(item.BindOptions.Propagation)
		}
		if item.VolumeOptions != nil && item.VolumeOptions.NoCopy {
			value += ",volume-nocopy"
		}
		arguments = append(arguments, "--mount", value)
	}
	if hostConfig.Privileged {
		arguments = append(arguments, "--privileged")
	}
	if hostConfig.Init != nil && *hostConfig.Init {
		arguments = append(arguments, "--init")
	}
	for _, value := range hostConfig.CapAdd {
		arguments = append(arguments, "--cap-add", value)
	}
	for _, value := range hostConfig.SecurityOpt {
		arguments = append(arguments, "--security-opt", value)
	}
	for _, mapping := range hostConfig.Devices {
		arguments = append(arguments, "--device", mapping.PathOnHost+":"+mapping.PathInContainer+":"+mapping.CgroupPermissions)
	}
	for _, request := range hostConfig.DeviceRequests {
		if request.Driver == "cdi" {
			for _, id := range request.DeviceIDs {
				arguments = append(arguments, "--device", id)
			}
		} else {
			arguments = append(arguments, "--gpus", "all")
		}
	}
	for _, spec := range publishSpecs {
		arguments = append(arguments, "--publish", spec)
	}
	arguments = append(arguments, resolved.RunArgs...)
	arguments = append(arguments, "--name", "devcontainer-"+resolved.DevContainerID)
	for _, name := range slices.Sorted(maps.Keys(config.Labels)) {
		arguments = append(arguments, "--label", name+"="+config.Labels[name])
	}
	if len(config.Entrypoint) > 0 {
		arguments = append(arguments, "--entrypoint", config.Entrypoint[0])
	}
	arguments = append(arguments, config.Image)
	arguments = append(arguments, config.Cmd...)
	return arguments, nil
}

func mergePlatformEnvironment(base, platform map[string]string) map[string]string {
	result := maps.Clone(base)
	if result == nil {
		result = map[string]string{}
	}
	maps.Copy(result, platform)
	var bypass []string
	seen := map[string]struct{}{}
	for _, value := range []string{base["NO_PROXY"], base["no_proxy"], platform["NO_PROXY"], platform["no_proxy"]} {
		for _, item := range strings.Split(value, ",") {
			item = strings.TrimSpace(item)
			key := strings.ToLower(item)
			if item == "" {
				continue
			}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			bypass = append(bypass, item)
		}
	}
	if len(bypass) > 0 {
		value := strings.Join(bypass, ",")
		result["NO_PROXY"], result["no_proxy"] = value, value
	}
	return result
}

func findRunArgsUser(arguments []string) string {
	for i := len(arguments) - 1; i >= 0; i-- {
		argument := arguments[i]
		if (argument == "-u" || argument == "--user") && i+1 < len(arguments) {
			return arguments[i+1]
		}
		if strings.HasPrefix(argument, "-u=") || strings.HasPrefix(argument, "--user=") {
			return argument[strings.IndexByte(argument, '=')+1:]
		}
	}
	return ""
}

func resolvePathInsideRoot(allowedRoot, value string) (string, error) {
	resolved, err := filepath.EvalSymlinks(value)
	if err != nil {
		return "", err
	}
	if allowedRoot != "" {
		relative, err := filepath.Rel(allowedRoot, resolved)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("path leaves the allowed path root")
		}
	}
	return resolved, nil
}

func (e *Engine) cleanupIncompleteCreate(ctx context.Context, ownerID, composeProject string) error {
	var result error
	if composeProject != "" {
		result = errors.Join(result, e.downComposeProject(ctx, composeProject))
	}
	query := client.Filters{}.Add("label", labelOwnerID+"="+ownerID)
	containers, err := e.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: query})
	if err != nil {
		return errors.Join(result, err)
	}
	for _, item := range containers.Items {
		if _, err := e.client.ContainerRemove(ctx, item.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func containerStartupScript(entrypoints []string) string {
	return "echo Container started\ntrap 'exit 0' TERM\n" + strings.Join(entrypoints, "\n") + "\nexec \"$@\"\nwhile sleep 1 & wait $!; do :; done"
}

func containerMounts(workspace, workspaceFolder, workspaceMount string, values []devcontainer.Mount) ([]mount.Mount, error) {
	configured, err := devContainerMounts(workspace, workspaceFolder, workspaceMount, values)
	if err != nil {
		return nil, err
	}
	result := make([]mount.Mount, 0, len(configured))
	for _, value := range configured {
		item := mount.Mount{Source: value.Source, Target: value.Target, Consistency: mount.Consistency(value.Consistency), ReadOnly: value.ReadOnly}
		switch value.Type {
		case "bind":
			item.Type = mount.TypeBind
			if value.BindPropagation != "" {
				item.BindOptions = &mount.BindOptions{Propagation: mount.Propagation(value.BindPropagation)}
			}
		case "volume":
			item.Type = mount.TypeVolume
			if value.VolumeNoCopy {
				item.VolumeOptions = &mount.VolumeOptions{NoCopy: true}
			}
		case "tmpfs":
			item.Type = mount.TypeTmpfs
		}
		result = append(result, item)
	}
	return result, nil
}

func devContainerMounts(workspace, workspaceFolder, workspaceMount string, values []devcontainer.Mount) ([]devcontainer.Mount, error) {
	workspaceConfig := devcontainer.Mount{Type: "bind", Source: workspace, Target: workspaceFolder}
	if strings.TrimSpace(workspaceMount) != "" {
		encoded, err := json.Marshal(workspaceMount)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(encoded, &workspaceConfig); err != nil {
			return nil, fmt.Errorf("decode workspaceMount: %w", err)
		}
	}
	values = append([]devcontainer.Mount{workspaceConfig}, values...)
	resolved := make([]devcontainer.Mount, 0, len(values))
	for _, value := range values {
		if err := value.Validate(); err != nil {
			return nil, err
		}
		resolved = slices.DeleteFunc(resolved, func(existing devcontainer.Mount) bool { return existing.Target == value.Target })
		resolved = append(resolved, value)
	}
	return resolved, nil
}
