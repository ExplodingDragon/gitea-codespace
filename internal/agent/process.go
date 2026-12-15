// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"gitea.dev/codespace/internal/cgroup"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
)

const DockerHost = "unix:///run/codespace/docker.sock"

// Supervise is the PID 1 branch of the Agent executable. The worker owns its
// normal os/exec children; only orphans reach this parent. A single wait4 loop
// therefore reaps orphaned processes without stealing os/exec exit statuses.
func Supervise(ctx context.Context, executable string, args []string, stdin, stdout, stderr *os.File) error {
	if os.Getpid() != 1 {
		return fmt.Errorf("agent supervisor must run as container PID 1")
	}
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGCHLD)
	defer signal.Stop(signals)
	child, err := os.StartProcess(executable, append([]string{executable}, args...), &os.ProcAttr{
		Env: os.Environ(), Files: []*os.File{stdin, stdout, stderr}, Sys: &syscall.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		return err
	}
	defer func() { _ = child.Release() }()
	var deadline <-chan time.Time
	ctxDone := ctx.Done()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		var status unix.WaitStatus
		for {
			pid, err := unix.Wait4(-1, &status, unix.WNOHANG, nil)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil && !errors.Is(err, unix.ECHILD) {
				return fmt.Errorf("reap Agent child: %w", err)
			}
			if pid <= 0 {
				break
			}
			if pid == child.Pid {
				if status.Exited() && status.ExitStatus() == 0 {
					return nil
				}
				return fmt.Errorf("agent worker exited: %v", status)
			}
		}
		select {
		case event := <-signals:
			if event == syscall.SIGCHLD {
				continue
			}
			// Signal the worker, not all of Docker's children: the worker must
			// first finish the active operation and then shut down the daemon.
			_ = child.Signal(event)
		case <-ctxDone:
			ctxDone = nil
			_ = child.Signal(syscall.SIGTERM)
		case <-deadline:
			_ = unix.Kill(-child.Pid, unix.SIGKILL)
			deadline = nil
		}
		if timer == nil {
			timer = time.NewTimer(50 * time.Second)
			deadline = timer.C
		}
	}
}

// DockerDaemon belongs to one volume writer and is stopped before releasing the
// journal lock. Its persistent data and volatile sockets have separate roots.
type DockerDaemon struct {
	command   *exec.Cmd
	done      chan struct{}
	err       error
	closeOnce sync.Once
	closeErr  error
}

func prepareTUNDevice(isolation string) error {
	const device = "/dev/net/tun"
	deviceNumber := unix.Mkdev(10, 200)
	var tun unix.Stat_t
	err := unix.Stat(device, &tun)
	if errors.Is(err, os.ErrNotExist) && isolation == "kata" {
		if err := os.MkdirAll("/dev/net", 0o755); err != nil {
			return fmt.Errorf("prepare Guest TUN directory: %w", err)
		}
		if err := unix.Mknod(device, unix.S_IFCHR|0o600, int(deviceNumber)); err != nil {
			return fmt.Errorf("create Guest TUN device: %w", err)
		}
		// mknod applies the process umask. Interface owners need read/write
		// access to attach their queues; the kernel checks ownership at TUNSETIFF.
		if err := os.Chmod(device, 0o666); err != nil {
			return fmt.Errorf("set Guest TUN device permissions: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("inspect Runtime TUN device: %w", err)
	} else if tun.Mode&unix.S_IFMT != unix.S_IFCHR || tun.Rdev != deviceNumber {
		return errors.New("Runtime /dev/net/tun must be character device 10:200")
	}
	tunFD, err := unix.Open(device, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open Runtime TUN device: %w", err)
	}
	defer unix.Close(tunFD)
	if _, err := unix.IoctlGetInt(tunFD, unix.TUNGETFEATURES); err != nil {
		return fmt.Errorf("Runtime kernel must support TUN/TAP: %w", err)
	}
	return nil
}

func StartDocker(ctx context.Context, directory, cdiSpecDirectory, isolation string, hierarchy cgroup.Reader, caBundlePath string, output io.Writer) (*DockerDaemon, error) {
	readyCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if err := prepareTUNDevice(isolation); err != nil {
		return nil, err
	}
	if isolation == "native" {
		// Docker needs its delegated cgroup and network sysctls writable.
		// Other sysctls can affect the node and retain their read-only mounts.
		if err := unix.Mount("", "/sys/fs/cgroup", "", unix.MS_REMOUNT, ""); err != nil {
			return nil, fmt.Errorf("make private Runtime cgroup writable: %w", err)
		}
		if err := unix.Mount("/proc/sys/net", "/proc/sys/net", "", unix.MS_BIND, ""); err != nil {
			return nil, fmt.Errorf("bind Runtime network sysctls: %w", err)
		}
		if err := unix.Mount("", "/proc/sys/net", "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
			return nil, fmt.Errorf("make Runtime network sysctls writable: %w", err)
		}
	}
	if isolation == "kata" || isolation == "native" {
		if err := hierarchy.EnableNesting(readyCtx); err != nil {
			return nil, fmt.Errorf("prepare Runtime cgroup nesting: %w", err)
		}
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("inspect Runtime network interfaces: %w", err)
	}
	mtu := runtimeNetworkMTU(interfaces)
	if mtu == 0 {
		return nil, fmt.Errorf("runtime has no usable network interface MTU")
	}
	arguments := []string{"--host=" + DockerHost, "--data-root=" + directory + "/docker",
		"--exec-root=/run/codespace/docker", "--pidfile=/run/codespace/docker.pid",
		"--feature=containerd-snapshotter=true", "--log-driver=local", "--live-restore=false", "--shutdown-timeout=30",
		fmt.Sprintf("--mtu=%d", mtu), fmt.Sprintf("--default-network-opt=bridge=com.docker.network.driver.mtu=%d", mtu)}
	if cdiSpecDirectory != "" {
		arguments = append(arguments, "--cdi-spec-dir="+cdiSpecDirectory)
	}
	command := exec.Command("dockerd", arguments...)
	command.Env = append(os.Environ(), "SSL_CERT_FILE="+caBundlePath)
	command.Stdout, command.Stderr = output, output
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start Docker daemon: %w", err)
	}
	daemon := &DockerDaemon{command: command, done: make(chan struct{})}
	go func() { daemon.err = command.Wait(); close(daemon.done) }()
	docker, err := client.New(client.WithHost(DockerHost))
	if err != nil {
		_ = daemon.Close()
		return nil, err
	}
	defer func() { _ = docker.Close() }()
	for {
		pingCtx, pingCancel := context.WithTimeout(readyCtx, time.Second)
		_, err := docker.Ping(pingCtx, client.PingOptions{})
		pingCancel()
		if err == nil {
			return daemon, nil
		}
		select {
		case <-daemon.done:
			return nil, fmt.Errorf("docker exited before becoming ready: %w", daemon.err)
		case <-readyCtx.Done():
			_ = daemon.Close()
			return nil, fmt.Errorf("wait for Docker: %w", readyCtx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func runtimeNetworkMTU(interfaces []net.Interface) int {
	mtu := 0
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagLoopback != 0 || networkInterface.Flags&net.FlagUp == 0 || networkInterface.MTU < 576 {
			continue
		}
		if mtu == 0 || networkInterface.MTU < mtu {
			mtu = networkInterface.MTU
		}
	}
	return mtu
}

func (d *DockerDaemon) Done() <-chan struct{} { return d.done }

func (d *DockerDaemon) Close() error {
	d.closeOnce.Do(func() {
		select {
		case <-d.done:
			d.closeErr = d.err
			return
		default:
		}
		_ = d.command.Process.Signal(syscall.SIGTERM)
		timer := time.NewTimer(35 * time.Second)
		defer timer.Stop()
		select {
		case <-d.done:
			d.closeErr = d.err
		case <-timer.C:
			_ = unix.Kill(-d.command.Process.Pid, unix.SIGKILL)
			<-d.done
			d.closeErr = errors.New("docker did not stop within its shutdown deadline")
		}
	})
	return d.closeErr
}
