// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package devcontainerruntime

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/format"
	"github.com/moby/moby/api/types/container"
)

const tunDevicePath = "/dev/net/tun"

func configureContainerNetworkDevices(config *container.Config, host *container.HostConfig) error {
	// Docker accepts mounts through several fields, including anonymous volumes.
	targets := slices.Collect(maps.Keys(host.Tmpfs))
	targets = slices.AppendSeq(targets, maps.Keys(config.Volumes))
	for _, item := range host.Mounts {
		targets = append(targets, item.Target)
	}
	for _, item := range host.Binds {
		parsed, err := format.ParseVolume(item)
		if err != nil {
			return fmt.Errorf("parse Dev Container bind mount: %w", err)
		}
		targets = append(targets, parsed.Target)
	}
	for _, target := range targets {
		switch path.Clean(target) {
		case "/dev", "/dev/net", tunDevicePath:
			return fmt.Errorf("mount at %s hides the runtime TUN device", target)
		}
	}
	// Named network namespaces need mount permission in addition to network
	// administration. The outer Runtime remains the isolation boundary.
	for _, capability := range []string{"NET_ADMIN", "NET_RAW", "SYS_ADMIN"} {
		if !slices.ContainsFunc(host.CapAdd, func(existing string) bool {
			return strings.TrimPrefix(strings.ToUpper(existing), "CAP_") == capability
		}) {
			host.CapAdd = append(host.CapAdd, capability)
		}
	}
	// Docker's default AppArmor profile denies namespace bind mounts even
	// with SYS_ADMIN. Preserve an explicitly selected user profile.
	if !slices.ContainsFunc(host.SecurityOpt, func(option string) bool {
		return strings.HasPrefix(option, "apparmor=") || strings.HasPrefix(option, "apparmor:")
	}) {
		host.SecurityOpt = append(host.SecurityOpt, "apparmor=unconfined")
	}
	// Normalize repeated device requests to a single read/write TUN mapping.
	devices := host.Devices[:0]
	for _, device := range host.Devices {
		if path.Clean(device.PathInContainer) != tunDevicePath {
			devices = append(devices, device)
			continue
		}
		if path.Clean(device.PathOnHost) != tunDevicePath {
			return fmt.Errorf("runtime TUN device conflicts with %s", device.PathOnHost)
		}
	}
	host.Devices = append(devices, container.DeviceMapping{PathOnHost: tunDevicePath, PathInContainer: tunDevicePath, CgroupPermissions: "rwm"})
	return nil
}
