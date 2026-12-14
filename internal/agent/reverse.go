// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"github.com/containernetworking/plugins/pkg/ns"
	"golang.org/x/sys/unix"
)

// reverseForwards owns listeners and connections across all SSH transports in
// this runtime. A stopped listener can retain established channels.
type reverseForwards struct {
	mu          sync.Mutex
	listeners   map[string]*reverseListener
	connections int
}

type reverseListener struct {
	id        string
	done      chan struct{}
	listeners []net.Listener
	pending   map[string]*pendingReverseConn
	active    map[string]net.Conn
	stopped   bool
}

type pendingReverseConn struct {
	connection net.Conn
	timer      *time.Timer
}

func (r *Runtime) listenReverse(ctx context.Context, target *agentv1.AccessTarget, request *agentv1.ReverseTCPListen, stream tcpAccessStream) error {
	if request.GetListenerId() == "" {
		return connect.NewError(connect.CodeInvalidArgument, "reverse listener ID is required")
	}
	if request.Port > 65535 {
		return connect.NewError(connect.CodeInvalidArgument, "reverse TCP bind is invalid")
	}
	var listeners []net.Listener
	err := inContainerNetwork(ctx, target.PrimaryContainerId, func(ns.NetNS) error {
		var err error
		listeners, err = listenTCPBind(ctx, request.Address, request.Port)
		return err
	})
	if err != nil {
		return fmt.Errorf("bind reverse listener: %w", err)
	}

	// Serialize registration with target replacement so an in-flight request
	// cannot publish a listener in a container that has just been retired.
	var state *reverseListener
	r.mu.RLock()
	if !r.matchesTargetLocked(target.PrimaryContainerId, target.Version) {
		err = connect.NewError(connect.CodeFailedPrecondition, "runtime access target changed")
	} else {
		state, err = r.forwards.register(request.ListenerId, listeners)
	}
	r.mu.RUnlock()
	if err != nil {
		for _, listener := range listeners {
			_ = listener.Close()
		}
		return err
	}
	return r.forwards.serve(ctx, state, stream)
}

// Literal addresses avoid DNS and make the network namespace of the socket
// explicit. Default loopback and wildcard bindings use both available families.
func listenTCPBind(ctx context.Context, address string, port uint32) ([]net.Listener, error) {
	var listeners []net.Listener
	addresses := []string{address}
	switch address {
	case "localhost":
		addresses = []string{"127.0.0.1", "::1"}
	case "", "*":
		addresses = []string{"0.0.0.0", "::"}
	default:
		if net.ParseIP(address) == nil {
			return nil, fmt.Errorf("bind address must be localhost, a wildcard or an IP address")
		}
	}
	for _, host := range addresses {
		network := "tcp6"
		if net.ParseIP(host).To4() != nil {
			network = "tcp4"
		}
		listener, err := (&net.ListenConfig{}).Listen(ctx, network, net.JoinHostPort(host, strconv.FormatUint(uint64(port), 10)))
		if err != nil {
			if len(addresses) > 1 && (errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EADDRNOTAVAIL)) {
				continue
			}
			for _, opened := range listeners {
				_ = opened.Close()
			}
			return nil, err
		}
		listeners = append(listeners, listener)
		port = uint32(listener.Addr().(*net.TCPAddr).Port)
	}
	if len(listeners) == 0 {
		return nil, fmt.Errorf("no address family is available for %q", address)
	}
	return listeners, nil
}

func (r *reverseForwards) register(id string, listeners []net.Listener) (*reverseListener, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listeners[id] != nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, "reverse listener is already registered")
	}
	if r.listeners == nil {
		r.listeners = make(map[string]*reverseListener)
	}
	state := &reverseListener{
		id: id, done: make(chan struct{}), listeners: listeners,
		pending: make(map[string]*pendingReverseConn), active: make(map[string]net.Conn),
	}
	r.listeners[id] = state
	return state, nil
}

func (r *reverseForwards) serve(ctx context.Context, state *reverseListener, stream tcpAccessStream) error {
	graceful := false
	defer func() {
		if !graceful {
			r.stop(state, true)
		}
	}()
	port := state.listeners[0].Addr().(*net.TCPAddr).Port
	if err := stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_ReverseTcpReady{ReverseTcpReady: &agentv1.ReverseTCPReady{Port: uint32(port)}}}); err != nil {
		return err
	}
	type accepted struct {
		connection net.Conn
		err        error
	}
	connections := make(chan accepted)
	for _, listener := range state.listeners {
		go func() {
			for {
				connection, err := listener.Accept()
				select {
				case connections <- accepted{connection, err}:
				case <-state.done:
					if connection != nil {
						_ = connection.Close()
					}
					return
				}
				if err != nil {
					return
				}
			}
		}()
	}
	control := make(chan error, 1)
	go func() {
		request, err := stream.Receive()
		if err == nil && !request.GetStopListening() {
			err = fmt.Errorf("expected stop-listening control frame")
		}
		control <- err
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state.done:
			return connect.NewError(connect.CodeUnavailable, "runtime reverse listener closed")
		case err := <-control:
			if err != nil {
				return err
			}
			graceful = true
			r.stop(state, false)
			return stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_ExitStatus{ExitStatus: 0}})
		case event := <-connections:
			if event.err != nil {
				return event.err
			}
			id := r.trackPending(state, event.connection)
			if id == "" {
				_ = event.connection.Close()
				continue
			}
			address := event.connection.RemoteAddr().(*net.TCPAddr)
			accepted := &agentv1.ReverseTCPConnection{ConnectionId: id, OriginHost: address.IP.String(), OriginPort: uint32(address.Port)}
			if err := stream.Send(&agentv1.AccessResponse{Frame: &agentv1.AccessResponse_ReverseTcpConnection{ReverseTcpConnection: accepted}}); err != nil {
				return err
			}
		}
	}
}

// A failed ticket or SSH channel setup must not hold a connection slot for
// the lifetime of the listener. Only unclaimed connections expire.
func (r *reverseForwards) trackPending(state *reverseListener, conn net.Conn) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if state.stopped || r.connections >= 64 {
		return ""
	}
	id := rand.Text()
	r.connections++
	state.pending[id] = &pendingReverseConn{
		connection: conn,
		timer: time.AfterFunc(30*time.Second, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if state.pending[id] != nil {
				delete(state.pending, id)
				r.connections--
				_ = conn.Close()
			}
		}),
	}
	return id
}

func (r *reverseForwards) accept(listenerID, connectionID string) (net.Conn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.listeners[listenerID]
	if state == nil || state.stopped || state.pending[connectionID] == nil {
		return nil, connect.NewError(connect.CodeNotFound, "reverse connection is no longer available")
	}
	pending := state.pending[connectionID]
	pending.timer.Stop()
	connection := pending.connection
	delete(state.pending, connectionID)
	state.active[connectionID] = connection
	return &reverseConn{Conn: connection, registry: r, listener: state, id: connectionID}, nil
}

func (r *reverseForwards) stop(state *reverseListener, closeActive bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked(state, closeActive)
}

func (r *reverseForwards) stopLocked(state *reverseListener, closeActive bool) {
	if !state.stopped {
		state.stopped = true
		close(state.done)
		for _, listener := range state.listeners {
			_ = listener.Close()
		}
	}
	for id, pending := range state.pending {
		pending.timer.Stop()
		_ = pending.connection.Close()
		delete(state.pending, id)
		r.connections--
	}
	if closeActive {
		for id, connection := range state.active {
			_ = connection.Close()
			delete(state.active, id)
			r.connections--
		}
	}
	if len(state.active) == 0 && r.listeners[state.id] == state {
		delete(r.listeners, state.id)
	}
}

func (r *reverseForwards) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, state := range r.listeners {
		r.stopLocked(state, true)
	}
}

type reverseConn struct {
	net.Conn
	registry *reverseForwards
	listener *reverseListener
	id       string
}

func (c *reverseConn) Close() error {
	c.registry.mu.Lock()
	if c.listener.active[c.id] != nil {
		delete(c.listener.active, c.id)
		c.registry.connections--
		if c.listener.stopped && len(c.listener.active) == 0 && c.registry.listeners[c.listener.id] == c.listener {
			delete(c.registry.listeners, c.listener.id)
		}
	}
	c.registry.mu.Unlock()
	return c.Conn.Close()
}

func (c *reverseConn) CloseWrite() error { return c.Conn.(*net.TCPConn).CloseWrite() }
