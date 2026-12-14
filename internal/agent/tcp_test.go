// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"io"
	"net"
	"testing"
	"time"

	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"github.com/stretchr/testify/require"
)

type fakeTCPAccessStream struct {
	requests  chan *agentv1.AccessRequest
	responses chan *agentv1.AccessResponse
}

func (s *fakeTCPAccessStream) Receive() (*agentv1.AccessRequest, error) {
	request, ok := <-s.requests
	if !ok {
		return nil, io.EOF
	}
	return request, nil
}

func (s *fakeTCPAccessStream) Send(response *agentv1.AccessResponse) error {
	s.responses <- response
	return nil
}

func tcpTestConnections(t *testing.T) (*net.TCPConn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	client, err := net.Dial("tcp4", listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	server, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Close() })
	return client.(*net.TCPConn), server
}

func TestBridgeTCPConnectionPreservesTCPHalfClose(t *testing.T) {
	client, server := tcpTestConnections(t)
	stream := &fakeTCPAccessStream{requests: make(chan *agentv1.AccessRequest, 2), responses: make(chan *agentv1.AccessResponse, 8)}
	done := make(chan error, 1)
	go func() { done <- bridgeTCPConnection(t.Context(), stream, server) }()

	require.True(t, (<-stream.responses).GetAccepted())
	require.NoError(t, client.CloseWrite())
	require.True(t, (<-stream.responses).GetStdoutEof())
	require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
	stream.requests <- &agentv1.AccessRequest{Frame: &agentv1.AccessRequest_Stdin{Stdin: []byte("half-close")}}
	stream.requests <- &agentv1.AccessRequest{Frame: &agentv1.AccessRequest_StdinEof{StdinEof: true}}
	data, err := io.ReadAll(client)
	require.NoError(t, err)
	require.Equal(t, []byte("half-close"), data)
	require.Equal(t, &agentv1.AccessResponse_ExitStatus{}, (<-stream.responses).Frame)
	require.NoError(t, <-done)
}

func TestBridgeTCPConnectionHandlesInputEOFBeforeOutputEOF(t *testing.T) {
	client, server := tcpTestConnections(t)
	stream := &fakeTCPAccessStream{requests: make(chan *agentv1.AccessRequest, 1), responses: make(chan *agentv1.AccessResponse, 8)}
	done := make(chan error, 1)
	go func() { done <- bridgeTCPConnection(t.Context(), stream, server) }()
	require.True(t, (<-stream.responses).GetAccepted())
	stream.requests <- &agentv1.AccessRequest{Frame: &agentv1.AccessRequest_StdinEof{StdinEof: true}}
	require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, err := client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	_, err = client.Write([]byte("output-after-input-eof"))
	require.NoError(t, err)
	require.NoError(t, client.CloseWrite())

	response := <-stream.responses
	require.Equal(t, []byte("output-after-input-eof"), response.GetStdout())
	require.True(t, (<-stream.responses).GetStdoutEof())
	require.Equal(t, &agentv1.AccessResponse_ExitStatus{}, (<-stream.responses).Frame)
	require.NoError(t, <-done)
}

func TestReverseListenerCancellationKeepsEstablishedConnection(t *testing.T) {
	var registry reverseForwards
	listeners, err := listenTCPBind(t.Context(), "127.0.0.1", 0)
	require.NoError(t, err)
	state, err := registry.register("listener", listeners)
	require.NoError(t, err)
	t.Cleanup(registry.close)
	stream := &fakeTCPAccessStream{requests: make(chan *agentv1.AccessRequest, 1), responses: make(chan *agentv1.AccessResponse, 4)}
	defer close(stream.requests)
	done := make(chan error, 1)
	go func() { done <- registry.serve(t.Context(), state, stream) }()
	port := (<-stream.responses).GetReverseTcpReady().GetPort()
	require.EqualValues(t, listeners[0].Addr().(*net.TCPAddr).Port, port)
	client, err := net.DialTimeout("tcp4", listeners[0].Addr().String(), time.Second)
	require.NoError(t, err)
	defer client.Close()
	id := (<-stream.responses).GetReverseTcpConnection().GetConnectionId()
	connection, err := registry.accept(state.id, id)
	require.NoError(t, err)
	defer connection.Close()

	stream.requests <- &agentv1.AccessRequest{Frame: &agentv1.AccessRequest_StopListening{StopListening: true}}
	require.NoError(t, <-done)
	require.NoError(t, connection.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = client.Write([]byte("alive"))
	require.NoError(t, err)
	buffer := make([]byte, 5)
	_, err = io.ReadFull(connection, buffer)
	require.NoError(t, err)
	require.Equal(t, "alive", string(buffer))

	registry.close()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = client.Read(buffer)
	require.ErrorIs(t, err, io.EOF)
}
