// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package devcontainerruntime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"

	"gitea.dev/codespace/devcontainer"
	containerdocker "gitea.dev/codespace/devcontainer/docker"
	"github.com/compose-spec/compose-go/v2/format"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

const defaultContainerShmSize = 64 * 1024 * 1024

func configureContainerDevices(config *container.Config, host *container.HostConfig, usbip USBIPContainerConfiguration) error {
	targets := map[string]struct{}{}
	for _, item := range host.Mounts {
		targets[path.Clean(item.Target)] = struct{}{}
	}
	for _, item := range host.Binds {
		parsed, err := format.ParseVolume(item)
		if err != nil {
			return fmt.Errorf("parse Dev Container bind mount: %w", err)
		}
		targets[path.Clean(parsed.Target)] = struct{}{}
	}
	for target := range host.Tmpfs {
		targets[path.Clean(target)] = struct{}{}
	}
	for target := range config.Volumes {
		targets[path.Clean(target)] = struct{}{}
	}
	for _, target := range []string{"/dev", "/dev/net", "/dev/net/tun"} {
		if _, exists := targets[target]; exists {
			return fmt.Errorf("runtime network devices require platform ownership of %s", target)
		}
	}
	// Named network namespaces need mount permission in addition to network
	// administration. The outer Runtime remains the isolation boundary.
	host.CapAdd = appendUniqueStrings(host.CapAdd, "NET_ADMIN", "NET_RAW", "SYS_ADMIN")
	// Docker's default AppArmor profile denies namespace bind mounts even
	// with SYS_ADMIN. Preserve an explicitly selected user profile.
	if !slices.ContainsFunc(host.SecurityOpt, func(option string) bool {
		return strings.HasPrefix(option, "apparmor=") || strings.HasPrefix(option, "apparmor:")
	}) {
		host.SecurityOpt = append(host.SecurityOpt, "apparmor=unconfined")
	}
	hasTUN := false
	for i, device := range host.Devices {
		if path.Clean(device.PathInContainer) != "/dev/net/tun" {
			continue
		}
		if path.Clean(device.PathOnHost) != "/dev/net/tun" {
			return fmt.Errorf("runtime TUN device conflicts with %s", device.PathOnHost)
		}
		host.Devices[i].CgroupPermissions = "rwm"
		hasTUN = true
	}
	if !usbip.Enabled {
		if !hasTUN {
			host.Devices = append(host.Devices, container.DeviceMapping{PathOnHost: "/dev/net/tun", PathInContainer: "/dev/net/tun", CgroupPermissions: "rwm"})
		}
		return nil
	}
	if _, exists := targets["/dev/pts"]; exists {
		return fmt.Errorf("kata USB/IP requires platform ownership of /dev/pts")
	}
	// The Guest devtmpfs already contains TUN. Allow it without creating a
	// second node over the shared device tree.
	devices, err := os.Open("/proc/devices")
	if err != nil {
		return fmt.Errorf("read Kata guest device classes: %w", err)
	}
	defer devices.Close()
	rules, err := usbIPDeviceCgroupRules(devices)
	if err != nil {
		return fmt.Errorf("read Kata guest device classes: %w", err)
	}
	host.Mounts = append(host.Mounts,
		mount.Mount{Type: mount.TypeBind, Source: usbip.DeviceRoot, Target: "/dev", BindOptions: &mount.BindOptions{NonRecursive: true}},
		mount.Mount{Type: mount.TypeBind, Source: usbip.DevptsRoot, Target: "/dev/pts", BindOptions: &mount.BindOptions{NonRecursive: true}},
	)
	if _, exists := targets["/dev/shm"]; !exists && (host.IpcMode.IsEmpty() || host.IpcMode.IsPrivate()) {
		size := host.ShmSize
		if size == 0 {
			size = defaultContainerShmSize
		}
		host.Mounts = append(host.Mounts, mount.Mount{Type: mount.TypeTmpfs, Target: "/dev/shm", TmpfsOptions: &mount.TmpfsOptions{SizeBytes: size, Mode: 0o1777}})
	}
	host.DeviceCgroupRules = appendUniqueStrings(host.DeviceCgroupRules, rules...)
	return nil
}

func usbIPDeviceCgroupRules(devices io.Reader) ([]string, error) {
	// TUN, USB bus, USB serial, ACM, I2C, SPI and USB miscellaneous devices use
	// fixed majors. HIDRAW and GPIO majors are allocated by the guest kernel.
	rules := []string{"c 10:200 rwm", "c 189:* rwm", "c 188:* rwm", "c 166:* rwm", "c 89:* rwm", "c 153:* rwm", "c 180:* rwm"}
	characters := false
	scanner := bufio.NewScanner(devices)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch line {
		case "Character devices:":
			characters = true
			continue
		case "Block devices:":
			characters = false
			continue
		}
		fields := strings.Fields(line)
		if !characters || len(fields) != 2 || (fields[1] != "hidraw" && fields[1] != "gpiochip") {
			continue
		}
		major, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("parse %s major: %w", fields[1], err)
		}
		rules = append(rules, fmt.Sprintf("c %d:* rwm", major))
	}
	return rules, scanner.Err()
}

func appendUniqueStrings(values []string, additions ...string) []string {
	for _, value := range additions {
		if !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values
}

func prepareUSBIPMessageQueue(ctx context.Context, engine *containerdocker.Engine, state *devcontainer.State, configuration USBIPContainerConfiguration) error {
	if !configuration.Enabled {
		return nil
	}
	pid, ipcMode, err := engine.ContainerProcess(ctx, state.PrimaryContainerID)
	if err != nil {
		return err
	}
	if ipcMode == "none" {
		return nil
	}
	root := "/proc/" + strconv.Itoa(pid) + "/root"
	arguments := []string{"--target", strconv.Itoa(pid), "--mount", "--ipc", "--wd=" + root}
	run := func(command ...string) error {
		process := exec.CommandContext(ctx, "nsenter", append(arguments, command...)...)
		output, err := process.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w: %s", command[0], err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	if err := run("mkdir", "-p", "dev/mqueue"); err != nil {
		return fmt.Errorf("prepare Dev Container message queue path: %w", err)
	}
	check := exec.CommandContext(ctx, "nsenter", append(arguments, "mountpoint", "-q", "dev/mqueue")...)
	if err := check.Run(); err == nil {
		return nil
	} else if exit := (&exec.ExitError{}); !errors.As(err, &exit) || (exit.ExitCode() != 1 && exit.ExitCode() != 32) {
		return fmt.Errorf("inspect Dev Container message queue mount: %w", err)
	}
	if err := run("mount", "--no-canonicalize", "-t", "mqueue", "-o", "nosuid,nodev,noexec", "mqueue", "dev/mqueue"); err != nil {
		return fmt.Errorf("mount Dev Container message queue: %w", err)
	}
	return nil
}
