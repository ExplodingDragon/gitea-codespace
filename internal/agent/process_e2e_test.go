// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"gitea.dev/codespace/internal/cgroup"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Run this binary with unshare --pid --fork --mount-proc in the isolated test
// Runtime Pod. The ordinary Go test process must not act as a host subreaper.
func TestAgentE2EPID1Supervision(t *testing.T) {
	if os.Getenv("CODESPACE_E2E") != "1" {
		t.Skip("requires an isolated Runtime Pod PID namespace")
	}
	require.Equal(t, 1, os.Getpid())
	directory := t.TempDir()
	ready := filepath.Join(directory, "ready")
	stopped := filepath.Join(directory, "stopped")
	orphan := filepath.Join(directory, "orphan")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	observed := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				observed <- ctx.Err()
				return
			case <-ticker.C:
				if _, err := os.Stat(ready); err == nil {
					data, err := os.ReadFile(orphan)
					pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
					if err != nil || parseErr != nil || pid <= 1 {
						continue
					}
					if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); errors.Is(err, os.ErrNotExist) {
						cancel()
						observed <- nil
						return
					}
				}
			}
		}
	}()
	// The short-lived intermediate shell leaves a child for PID 1 to reap.
	// TERM must reach the worker first, allowing its cleanup trap to complete.
	err := Supervise(ctx, "/bin/sh", []string{"-c", `trap 'printf stopped > "$2"; exit 0' TERM INT
sh -c 'sleep 0.01 & printf "%s" "$!" > "$1"' orphan "$3"
sleep 0.05
printf ready > "$1"
while :; do sleep 0.05; done`, "worker", ready, stopped, orphan}, os.Stdin, os.Stdout, os.Stderr)
	require.NoError(t, err)
	require.NoError(t, <-observed)
	data, err := os.ReadFile(stopped)
	require.NoError(t, err)
	require.Equal(t, "stopped", string(data))
}

func TestAgentE2EDockerSupervision(t *testing.T) {
	if os.Getenv("CODESPACE_E2E") != "1" {
		t.Skip("requires an isolated Runtime Pod")
	}
	require.NoError(t, os.MkdirAll("/run/codespace", 0o700))
	directory, err := os.MkdirTemp("/var/lib/codespace", "agent-docker-")
	require.NoError(t, err)
	// Sysbox retains its data-root mount until Pod teardown. The enclosing
	// Kubernetes test owns the disposable Pod/PVC and reclaims it there.
	_, hierarchy, err := cgroup.Discover()
	require.NoError(t, err)
	isolation := os.Getenv("CODESPACE_RUNTIME_ISOLATION")
	require.Contains(t, []string{"kata", "native", "sysbox"}, isolation)
	daemon, err := StartDocker(t.Context(), directory, "", isolation, hierarchy, defaultSystemCABundlePath, os.Stderr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	docker, err := client.New(client.WithHost(DockerHost))
	require.NoError(t, err)
	defer func() { _ = docker.Close() }()
	if isolation == "native" {
		for path, readOnly := range map[string]bool{"/proc/sys": true, "/proc/sys/net": false} {
			var stat unix.Statfs_t
			require.NoError(t, unix.Statfs(path, &stat))
			require.Equal(t, readOnly, stat.Flags&unix.ST_RDONLY != 0, path)
		}
	}
	t.Run("network namespace delivery", func(t *testing.T) {
		usb := &USBIPRuntime{enabled: true}
		t.Cleanup(usb.StopNetworkDelivery)
		// Restarting the watcher must release the previous subscription. No
		// physical USB device is needed to exercise its Docker/netlink lifecycle.
		require.NoError(t, usb.StartNetworkDelivery(t.Context(), "network-test"))
		require.NoError(t, usb.StartNetworkDelivery(t.Context(), "network-test"))
		source, err := ns.TempNetNS()
		require.NoError(t, err)
		defer func() { require.NoError(t, source.Close()) }()
		target, err := ns.TempNetNS()
		require.NoError(t, err)
		defer func() { require.NoError(t, target.Close()) }()
		// Two isolated namespaces reproduce a conflicting interface name without
		// touching the Runtime's management interface or requiring physical USB.
		for _, namespace := range []ns.NetNS{source, target} {
			require.NoError(t, namespace.Do(func(ns.NetNS) error {
				return netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "test0"}, PeerName: "peer0"})
			}))
		}
		var deliveredName string
		require.NoError(t, source.Do(func(ns.NetNS) error {
			link, err := netlink.LinkByName("test0")
			if err != nil {
				return err
			}
			return moveUSBNetworkLink(link, int(target.Fd()))
		}))
		require.NoError(t, target.Do(func(ns.NetNS) error {
			links, err := netlink.LinkList()
			if err != nil {
				return err
			}
			names := make([]string, 0, len(links))
			for _, link := range links {
				names = append(names, link.Attrs().Name)
				if strings.HasPrefix(link.Attrs().Name, "usb") {
					deliveredName = link.Attrs().Name
				}
			}
			if _, err := netlink.LinkByName("test0"); err != nil {
				return fmt.Errorf("original interface missing among %v: %w", names, err)
			}
			return nil
		}))
		require.Regexp(t, `^usb[0-9]+$`, deliveredName)
	})
	interfaces, err := net.Interfaces()
	require.NoError(t, err)
	mtu := strconv.Itoa(runtimeNetworkMTU(interfaces))
	const mtuOption = "com.docker.network.driver.mtu"
	for _, test := range []struct {
		name    string
		options map[string]string
		mtu     string
	}{
		{name: "bridge", mtu: mtu},
		{name: "compose-default", mtu: mtu},
		{name: "explicit-mtu", options: map[string]string{mtuOption: "1400"}, mtu: "1400"},
	} {
		if test.name != "bridge" {
			_, err := docker.NetworkCreate(t.Context(), test.name, client.NetworkCreateOptions{Driver: "bridge", Options: test.options})
			require.NoError(t, err)
		}
		info, err := docker.NetworkInspect(t.Context(), test.name, client.NetworkInspectOptions{})
		require.NoError(t, err)
		require.Equal(t, test.mtu, info.Network.Options[mtuOption], test.name)
	}
	require.NoError(t, daemon.Close())
	select {
	case <-daemon.Done():
	default:
		t.Fatal("Docker shutdown returned before the daemon exited")
	}
}

// The persistence fixture installs this test binary atomically, then execs it
// as PID 1. Its worker uses the same mounts and Docker lifecycle as the Agent.
func TestAgentE2EDockerRuntime(t *testing.T) {
	if os.Getenv("CODESPACE_E2E") != "1" {
		t.Skip("requires an isolated Runtime Pod")
	}
	if os.Getpid() == 1 {
		require.NoError(t, Supervise(t.Context(), os.Args[0], os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
		return
	}
	ctx, cancel := signal.NotifyContext(t.Context(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if device := os.Getenv("CODESPACE_DATA_DEVICE"); device != "" {
		unmount, err := MountDataVolume(ctx, device, "/var/lib/codespace", func(_ context.Context, initialized bool) error {
			if !initialized && os.Getenv("CODESPACE_E2E_INITIALIZE_VOLUME") != "1" {
				return fmt.Errorf("replacement Pod requires the existing filesystem")
			}
			return nil
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, unmount()) }()
	}
	require.NoError(t, os.MkdirAll("/run/codespace", 0o755))
	_, hierarchy, err := cgroup.Discover()
	require.NoError(t, err)
	daemon, err := StartDocker(ctx, "/var/lib/codespace", "", os.Getenv("CODESPACE_RUNTIME_ISOLATION"), hierarchy, defaultSystemCABundlePath, os.Stderr)
	require.NoError(t, err)
	defer func() { require.NoError(t, daemon.Close()) }()
	select {
	case <-ctx.Done():
	case <-daemon.Done():
		t.Fatalf("Docker exited unexpectedly: %v", daemon.err)
	}
}
