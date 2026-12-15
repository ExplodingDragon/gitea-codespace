// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package devcontainerruntime

import (
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/stretchr/testify/require"
)

func TestRuntimeDeviceMountConflicts(t *testing.T) {
	for name, test := range map[string]struct {
		config container.Config
		host   container.HostConfig
	}{
		"bind":   {host: container.HostConfig{Binds: []string{"/tmp/dev:/dev"}}},
		"mount":  {host: container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeBind, Source: "/tmp/net", Target: "/dev/net/"}}}},
		"volume": {config: container.Config{Volumes: map[string]struct{}{"/dev": {}}}},
		"tmpfs":  {host: container.HostConfig{Tmpfs: map[string]string{"/dev/net/tun": ""}}},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, configureContainerNetworkDevices(&test.config, &test.host), "hides the runtime TUN device")
		})
	}
}

func TestRuntimeTUNDevice(t *testing.T) {
	config := &container.Config{}
	host := &container.HostConfig{CapAdd: []string{"CAP_NET_ADMIN"}}
	require.NoError(t, configureContainerNetworkDevices(config, host))
	require.ElementsMatch(t, []string{"CAP_NET_ADMIN", "NET_RAW", "SYS_ADMIN"}, host.CapAdd)
	require.Equal(t, []string{"apparmor=unconfined"}, host.SecurityOpt)
	want := []container.DeviceMapping{{PathOnHost: "/dev/net/tun", PathInContainer: "/dev/net/tun", CgroupPermissions: "rwm"}}
	require.Equal(t, want, host.Devices)

	host.SecurityOpt = []string{"apparmor=custom"}
	host.Devices[0].CgroupPermissions = "r"
	additional := container.DeviceMapping{PathOnHost: "/dev/fuse", PathInContainer: "/dev/fuse", CgroupPermissions: "rw"}
	host.Devices = append(host.Devices, additional, want[0])
	require.NoError(t, configureContainerNetworkDevices(config, host))
	require.ElementsMatch(t, append(want, additional), host.Devices)
	require.Equal(t, []string{"apparmor=custom"}, host.SecurityOpt)

	host.Devices = append(host.Devices, container.DeviceMapping{PathOnHost: "/dev/other", PathInContainer: "/dev/net/tun"})
	require.ErrorContains(t, configureContainerNetworkDevices(config, host), "TUN device conflicts")
}
