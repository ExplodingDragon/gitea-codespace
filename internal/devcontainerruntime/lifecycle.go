// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package devcontainerruntime

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"gitea.dev/codespace/devcontainer"
	containerdocker "gitea.dev/codespace/devcontainer/docker"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"gitea.dev/codespace/internal/runtimeplatform"
	"gitea.dev/codespace/internal/webide"
)

//go:embed builtin/configure-git.sh
var configureGitScript string

//go:embed builtin/configure-native-groups.sh
var configureNativeGroupsScript string

// Outcome records the Dev Container and the optional platform services that
// were actually started for this lifecycle action.
type Outcome struct {
	Environment   *devcontainer.State
	WebIDEStarted bool
}

// Apply executes one validated lifecycle request against the local Docker daemon.
func Apply(ctx context.Context, request Request, stdout, stderr io.Writer) (_ *Outcome, returnErr error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if request.DevContainer.WebIDE.Enabled() && (request.Action == "create" || request.Action == "resume") {
		_, _ = fmt.Fprintf(stdout, "[INFO] [webide] Validating %s Provider bundle\n", request.DevContainer.WebIDE.Provider)
		err := webide.Prepare(string(request.DevContainer.WebIDE.Provider))
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "[WARN] [webide] Provider bundle preparation failed; continuing without Web IDE: %v\n", err)
			request.DevContainer.WebIDE = WebIDEConfiguration{}
		}
	}
	engine, err := containerdocker.New(ctx, stdout, stderr)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, engine.Close()) }()
	engine.BeforeContainerStart = prepareContainerTrust
	outcome := &Outcome{}
	ready := func(state *devcontainer.State, _ devcontainer.LifecycleStage) error {
		outcome.Environment = state
		if request.DevContainer.WebIDE.Enabled() {
			if err := startWebIDE(ctx, engine, state, request.Secrets, request.DevContainer.WebIDE, request.Action == "create", stdout); err != nil {
				_, _ = fmt.Fprintf(stderr, "[WARN] [webide] Provider startup failed; continuing without Web IDE: %v\n", err)
			} else {
				outcome.WebIDEStarted = true
			}
		}
		if request.Ready != nil {
			return request.Ready(outcome)
		}
		return nil
	}
	var state *devcontainer.State
	switch request.Action {
	case "create":
		options, err := buildCreateOptions(request, platformGiteaCLIPath)
		if err != nil {
			return nil, err
		}
		for _, mount := range options.AdditionalMounts {
			if _, err := os.Stat(mount.Source); err != nil {
				return nil, fmt.Errorf("inspect platform mount %s: %w", mount.Source, err)
			}
		}
		options.CustomizeImage = imageCustomization(request.DevContainer.LifecycleScript)
		options.Debug = request.Debug
		options.HostCgroup = request.HostCgroup
		options.Ready = ready
		options.PrepareLifecycle = func(ctx context.Context, engine *containerdocker.Engine, state *devcontainer.State) error {
			if err := prepareContainerStart(ctx, engine, state, request, stdout); err != nil {
				return err
			}
			_, _, err := ConfiguredEndpoints(state)
			return err
		}
		state, err = engine.Create(ctx, options)
		if err != nil {
			return nil, err
		}
	case "resume":
		state, err = engine.Start(ctx, request.Environment, request.HostUser, request.LocalEnvironment, request.Secrets, func(ctx context.Context, engine *containerdocker.Engine, state *devcontainer.State) error {
			return prepareContainerStart(ctx, engine, state, request, stdout)
		}, request.RunLifecycle, ready)
		if err != nil {
			// Start may have started some or all containers before preparing
			// Runtime-owned mounts and lifecycle hooks. Stop the saved environment
			// on failure; cancellation hands shutdown to the Agent-owned Docker.
			if request.Debug {
				engine.WriteDiagnostics(ctx, request.OwnerID)
			}
			stopContext, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			_, stopErr := engine.Stop(stopContext, request.Environment)
			return nil, errors.Join(err, stopErr)
		}
	case "stop", "delete":
		var lifecycleErr error
		if request.Action == "stop" {
			lifecycleErr = runTemplateLifecycle(ctx, request, engine, request.Environment, "stop", stdout)
		}
		if lifecycleErr != nil {
			_, _ = fmt.Fprintf(stderr, "[WARN] [lifecycle] Template stop command failed; continuing container cleanup: %v\n", lifecycleErr)
			if request.Debug {
				engine.WriteDiagnostics(ctx, request.OwnerID)
			}
		}
		if request.BeforeContainerStop != nil {
			request.BeforeContainerStop()
		}
		stopContext, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		state, stopErr := engine.Stop(stopContext, request.Environment)
		if stopErr != nil && lifecycleErr == nil && request.Debug {
			engine.WriteDiagnostics(ctx, request.OwnerID)
		}
		return &Outcome{Environment: state}, stopErr
	default:
		state, err := engine.Inspect(ctx, request.Environment)
		return &Outcome{Environment: state}, err
	}
	outcome.Environment = state
	return outcome, nil
}

func prepareContainerStart(ctx context.Context, engine *containerdocker.Engine, state *devcontainer.State, request Request, stdout io.Writer) error {
	_, _ = fmt.Fprintln(stdout, "[INFO] [container] Configuring runtime environment and commands")
	if len(request.Native.CDIDeviceIDs) > 0 {
		arguments := []string{"/bin/sh", "-c", configureNativeGroupsScript, "sh", state.RemoteUser}
		for _, gid := range request.Native.AdditionalGroups {
			arguments = append(arguments, strconv.FormatUint(uint64(gid), 10))
		}
		if err := engine.Run(ctx, state.PrimaryContainerID, "0", "/", arguments, nil, nil); err != nil {
			return fmt.Errorf("configure remote user device groups: %w", err)
		}
	}
	// Login-shell probing can load the profile; keep credentials out of saved state.
	for name := range request.Secrets {
		delete(state.RemoteEnvironment, name)
	}
	if err := prepareRuntimeAccess(ctx, engine, state); err != nil {
		return err
	}
	if err := prepareUSBIPMessageQueue(ctx, engine, state, request.USBIP); err != nil {
		return err
	}
	if request.StartUSBNetworkDelivery != nil {
		if err := request.StartUSBNetworkDelivery(ctx, state.PrimaryContainerID); err != nil {
			return fmt.Errorf("start USB network delivery: %w", err)
		}
	}
	maps.Copy(state.RemoteEnvironment, request.Native.Environment)
	if err := configureRuntimeCommands(ctx, engine, state, request); err != nil {
		return err
	}
	state.RemoteEnvironment["NODE_EXTRA_CA_CERTS"] = containerPlatformCAPath
	state.RemoteEnvironment["SSL_CERT_FILE"] = containerCABundlePath
	values := map[string]string{
		"GITEA_URL":               request.GiteaURL,
		"GITEA_CREDENTIAL_HELPER": runtimeplatform.GitCredentialHelper(containerGitDirectory + "/token"),
		"GITEA_SSH_COMMAND":       runtimeplatform.GitSSHCommand(containerGitDirectory),
		"GITEA_CA_BUNDLE":         containerCABundlePath,
	}
	if request.Action == "create" {
		values["GITEA_GIT_USER_NAME"] = request.GitUserName
		values["GITEA_GIT_USER_EMAIL"] = request.GitUserEmail
		values["GITEA_WORKSPACE"] = state.RemoteWorkdir
	} else {
		values["GITEA_REFRESH_GIT_ACCESS"] = "true"
	}
	_, _ = fmt.Fprintln(stdout, "[INFO] [container] Configuring Git access")
	if err := engine.Run(ctx, state.PrimaryContainerID, state.RemoteUser, state.RemoteWorkdir, []string{"/bin/sh", "-c", configureGitScript}, values, nil); err != nil {
		return fmt.Errorf("configure Git in Dev Container: %w", err)
	}
	return runTemplateLifecycle(ctx, request, engine, state, "start", stdout)
}

func runTemplateLifecycle(ctx context.Context, request Request, engine *containerdocker.Engine, state *devcontainer.State, action string, stdout io.Writer) error {
	if strings.TrimSpace(request.DevContainer.LifecycleScript) == "" {
		return nil
	}
	run := func(ctx context.Context) error {
		if action == "stop" {
			running, err := engine.ContainerRunning(ctx, state.PrimaryContainerID)
			if cerrdefs.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("inspect Dev Container before stop lifecycle: %w", err)
			}
			if !running {
				return nil
			}
		}
		lifecycleContext, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		_, _ = fmt.Fprintf(stdout, "[INFO] [lifecycle] Running environment-template %s command\n", action)
		if err := engine.Run(lifecycleContext, state.PrimaryContainerID, "0", state.RemoteWorkdir, []string{"/bin/sh", templateLifecycleScriptPath, action}, nil, nil); err != nil {
			return fmt.Errorf("run environment-template lifecycle %s: %w", action, err)
		}
		return nil
	}
	if request.RunTemplateLifecycle != nil {
		return request.RunTemplateLifecycle(ctx, action, run)
	}
	return run(ctx)
}

func startWebIDE(ctx context.Context, engine *containerdocker.Engine, state *devcontainer.State, secrets map[string]string, configuration WebIDEConfiguration, initialize bool, stdout io.Writer) error {
	_, _ = fmt.Fprintf(stdout, "[INFO] [webide] Preparing %s settings and extensions\n", configuration.Provider)
	values := devcontainer.ProcessEnvironment(state.RemoteEnvironment, secrets)
	values["CODESPACE_WEB_IDE_PROVIDER"] = string(configuration.Provider)
	values["CODESPACE_WEB_IDE_PROGRAM_DIR"] = webide.ContainerProgramPath
	values["CODESPACE_WEB_IDE_DATA_DIR"] = webide.ContainerDataPath
	values["CODESPACE_WEB_IDE_WORKSPACE"] = state.RemoteWorkdir
	values["CODESPACE_WEB_IDE_ADDRESS"] = fmt.Sprintf("127.0.0.1:%d", runtimeendpoint.WorkspaceEndpointPort)
	templateOptions := json.RawMessage(configuration.Options.Raw)
	if len(templateOptions) == 0 {
		templateOptions = json.RawMessage(`{}`)
	}
	repositoryOptions := state.Configuration.Customizations[string(configuration.Provider)]
	if len(repositoryOptions) == 0 {
		repositoryOptions = json.RawMessage(`{}`)
	}
	payload, err := json.Marshal(struct {
		ProtocolVersion   int             `json:"protocolVersion"`
		Initialize        bool            `json:"initialize"`
		TemplateOptions   json.RawMessage `json:"templateOptions"`
		RepositoryOptions json.RawMessage `json:"repositoryOptions"`
	}{webide.ProviderProtocolVersion, initialize, templateOptions, repositoryOptions})
	if err != nil {
		return fmt.Errorf("encode Web IDE configuration: %w", err)
	}
	uid, gid, err := engine.RemoteUserIDs(ctx, state)
	if err != nil {
		return err
	}
	// The image may retain a remote UID different from the Runtime user.
	dataPath := webide.ProviderDataPath(string(configuration.Provider))
	if err := os.Chown(dataPath, uid, gid); err != nil {
		return fmt.Errorf("set Web IDE data directory %s owner to %d:%d: %w", dataPath, uid, gid, err)
	}
	prepare := webide.ContainerProgramPath + "/" + webide.PrepareProgram
	if err := engine.Run(ctx, state.PrimaryContainerID, state.RemoteUser, state.RemoteWorkdir, []string{prepare}, values, bytes.NewReader(payload)); err != nil {
		return fmt.Errorf("prepare %s Web IDE: %w", configuration.Provider, err)
	}
	serve := webide.ContainerProgramPath + "/" + webide.ServeProgram
	if err := engine.RunDetached(ctx, state.PrimaryContainerID, state.RemoteUser, state.RemoteWorkdir, []string{serve}, values); err != nil {
		return fmt.Errorf("start %s Web IDE Provider: %w", configuration.Provider, err)
	}
	_, _ = fmt.Fprintf(stdout, "[INFO] [webide] %s preparation completed; start request accepted\n", configuration.Provider)
	return nil
}
