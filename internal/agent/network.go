// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"connectrpc.com/connect/v2"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/moby/moby/client"
)

// Create the socket on a namespace-locked thread. Once created, it retains
// the container's network namespace for the duration of the stream.
func inContainerNetwork(ctx context.Context, containerID string, open func(ns.NetNS) error) error {
	api, err := client.New(client.WithHost(DockerHost))
	if err != nil {
		return err
	}
	defer api.Close()
	info, err := api.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	state := info.Container.State
	if state == nil || !state.Running || state.Pid <= 0 {
		return connect.NewError(connect.CodeFailedPrecondition, "target container is not running")
	}
	return ns.WithNetNSPath(fmt.Sprintf("/proc/%d/ns/net", state.Pid), open)
}

func (r *Runtime) connectTCP(ctx context.Context, target *agentv1.AccessTarget, containerID string, port uint32, stream tcpAccessStream) error {
	if containerID == "" || port == 0 || port > 65535 {
		return connect.NewError(connect.CodeInvalidArgument, "TCP target is invalid")
	}
	var connection net.Conn
	err := inContainerNetwork(ctx, containerID, func(ns.NetNS) error {
		var err error
		connection, err = dialLoopback(ctx, port)
		return err
	})
	if err != nil {
		return fmt.Errorf("connect target container port %d: %w", port, err)
	}
	r.mu.RLock()
	current := r.matchesTargetLocked(target.PrimaryContainerId, target.Version)
	r.mu.RUnlock()
	if !current {
		_ = connection.Close()
		return connect.NewError(connect.CodeFailedPrecondition, "runtime access target changed")
	}
	return bridgeTCPConnection(ctx, stream, connection)
}

// Call on the namespace-locked thread. Literal, single-family addresses avoid
// DNS and Happy Eyeballs goroutines, which do not inherit that namespace.
func dialLoopback(ctx context.Context, port uint32) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var failures []error
	for _, address := range []struct{ network, host string }{{"tcp4", "127.0.0.1"}, {"tcp6", "::1"}} {
		connection, err := (&net.Dialer{}).DialContext(ctx, address.network, net.JoinHostPort(address.host, strconv.FormatUint(uint64(port), 10)))
		if err == nil {
			return connection, nil
		}
		failures = append(failures, err)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.Join(failures...)
}
