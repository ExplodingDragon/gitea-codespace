// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package devcontainerruntime translates Manager Runtime configuration into
// Dev Container engine operations and Agent endpoint state.
package devcontainerruntime

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"gitea.dev/codespace/devcontainer"
	containerdocker "gitea.dev/codespace/devcontainer/docker"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"gitea.dev/codespace/internal/webide"
	"github.com/moby/moby/api/types/container"
)

const (
	containerPlatformCAPath = "/var/lib/gitea-codespace/ca/bundle.pem"
	containerCABundlePath   = "/var/lib/gitea-codespace/trust/bundle.pem"
)

// NativeTargets checks manual mappings in the template and resolved CDI edits
// in the Agent. Both share the primary container's mount namespace.
type NativeTargets map[string]any

// Add returns true for the first occurrence of a mapping. Several devices can
// legitimately share the same driver mount, but must agree on its contents.
func (targets NativeTargets) Add(target string, mapping any) (bool, error) {
	target = filepath.Clean(target)
	for _, reserved := range []string{
		"/var/lib/gitea-codespace", "/usr/local/libexec/gitea-codespace",
		ContainerRuntimeBinary, containerEndpointBinary, containerEventBinary, containerGiteaCLIPath,
		containerProfilePath, containerSystemdDropInPath, templateLifecycleScriptPath, tunDevicePath,
	} {
		if target == "/" || target == reserved || strings.HasPrefix(target, reserved+"/") || strings.HasPrefix(reserved, target+"/") {
			return false, fmt.Errorf("native device target %q is reserved for the Codespace runtime", target)
		}
	}
	if previous, exists := targets[target]; exists {
		if !reflect.DeepEqual(previous, mapping) {
			return false, fmt.Errorf("conflicting native device target %q", target)
		}
		return false, nil
	}
	targets[target] = mapping
	return true, nil
}

func buildCreateOptions(request Request, giteaCLIPath string) (containerdocker.CreateOptions, error) {
	// Directory mounts follow atomically replaced credentials and recreated sockets.
	mounts := []devcontainer.Mount{
		{Type: "bind", Source: RuntimeGitExportDirectory, Target: containerGitDirectory, ReadOnly: true},
		{Type: "bind", Source: "/run/codespace/ca", Target: filepath.Dir(containerPlatformCAPath), ReadOnly: true},
		{Type: "bind", Source: "/usr/local/bin/gitea-codespace", Target: ContainerRuntimeBinary, ReadOnly: true},
		{Type: "bind", Source: filepath.Dir(runtimeendpoint.AgentSocketPath), Target: filepath.Dir(runtimeendpoint.ContainerSocketPath), ReadOnly: true},
		{Type: "bind", Source: filepath.Dir(RuntimeEnvironmentPath), Target: filepath.Dir(containerEnvironmentPath), ReadOnly: true},
		{Type: "bind", Source: RuntimeSystemdDropInPath, Target: containerSystemdDropInPath, ReadOnly: true},
	}
	if request.DevContainer.GiteaCLI {
		info, err := os.Lstat(giteaCLIPath)
		if err != nil {
			return containerdocker.CreateOptions{}, fmt.Errorf("inspect platform Gitea CLI asset: %w", err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return containerdocker.CreateOptions{}, fmt.Errorf("platform Gitea CLI asset %s must be an executable regular file", giteaCLIPath)
		}
		mounts = append(mounts, devcontainer.Mount{Type: "bind", Source: giteaCLIPath, Target: platformGiteaCLIPath, ReadOnly: true})
	}
	if request.DevContainer.WebIDE.Enabled() {
		mounts = append(mounts,
			devcontainer.Mount{Type: "bind", Source: webide.ProgramRootPath, Target: webide.ContainerProgramPath, ReadOnly: true},
			devcontainer.Mount{Type: "bind", Source: webide.ProviderDataPath(string(request.DevContainer.WebIDE.Provider)), Target: webide.ContainerDataPath},
		)
	}
	injected := make([]devcontainer.InjectedFeature, 0, len(request.DevContainer.Features))
	for _, feature := range request.DevContainer.Features {
		options := map[string]json.RawMessage{}
		if len(feature.Options.Raw) != 0 {
			if err := json.Unmarshal(feature.Options.Raw, &options); err != nil {
				return containerdocker.CreateOptions{}, fmt.Errorf("decode Dev Container Feature %s options: %w", feature.Reference, err)
			}
		}
		injected = append(injected, devcontainer.InjectedFeature{Reference: strings.TrimSpace(feature.Reference), Origin: "environment template", Options: options})
	}
	containerEnvironment := map[string]string{
		"GITEA_INSTANCE_URL": request.GiteaURL,
	}
	if request.DevContainer.GiteaCLI {
		containerEnvironment["GITEA_CLI_NO_UPDATE_NOTIFIER"] = "1"
	}
	// The CA bundle is mounted at runtime, after Feature image builds finish.
	platformEnvironment := map[string]string{
		"NODE_EXTRA_CA_CERTS": containerPlatformCAPath,
		"SSL_CERT_FILE":       containerCABundlePath,
	}
	for _, name := range devcontainer.ProxyVariableNames() {
		if value := request.LocalEnvironment[name]; value != "" {
			platformEnvironment[name] = value
		}
	}
	return containerdocker.CreateOptions{
		OwnerID:             request.OwnerID,
		Workspace:           request.Workspace,
		Source:              request.Source,
		AllowedPathRoot:     request.Workspace,
		HostUser:            request.HostUser,
		LocalEnvironment:    request.LocalEnvironment,
		PlatformEnvironment: platformEnvironment,
		Secrets:             request.Secrets,
		Cache:               request.Cache,
		MutateConfiguration: func(resolved *devcontainer.ResolvedConfiguration) error {
			var customization struct {
				BuildCache json.RawMessage `json:"buildCache"`
			}
			if raw := resolved.Customizations["gitea"]; len(raw) != 0 {
				if err := json.Unmarshal(raw, &customization); err != nil {
					return fmt.Errorf("decode customizations.gitea: %w", err)
				}
			}
			enabled := request.DevContainer.BuildCache
			if raw := customization.BuildCache; len(raw) != 0 {
				var value *bool
				if err := json.Unmarshal(raw, &value); err != nil || value == nil {
					return fmt.Errorf("customizations.gitea.buildCache must be a boolean")
				}
				enabled = enabled && *value
			}
			if !enabled {
				resolved.Cache.BuildRegistry, resolved.Cache.BuildScope = "", ""
			}
			return nil
		},
		RunLifecycle:     request.RunLifecycle,
		InjectedFeatures: injected,
		AdditionalMounts: mounts,
		Labels:           map[string]string{"dev.gitea.codespace.resource-uid": request.OwnerID},
		PlatformDevices: containerdocker.PlatformDevices{
			CDI: request.Native.CDIDeviceIDs, Capabilities: request.Native.Capabilities, ProvidesGPU: request.Native.ProvidesGPU,
		},
		MutateContainer: func(config *container.Config, host *container.HostConfig) error {
			// Runtime-only values must not enter Feature builds or their cache keys.
			environment := make(map[string]string, len(config.Env)+len(containerEnvironment))
			for _, item := range config.Env {
				if name, value, ok := strings.Cut(item, "="); ok {
					environment[name] = value
				}
			}
			maps.Copy(environment, containerEnvironment)
			config.Env = devcontainer.EnvironmentList(environment)
			return configureContainerNetworkDevices(config, host)
		},
	}, nil
}
