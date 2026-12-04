// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package runtimecmd implements commands injected into a Dev Container.
package runtimecmd

import (
	"context"
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"gitea.dev/codespace/internal/rpc/agent/v1/agentv1connect"
)

func endpointClient() (agentv1connect.RuntimeEndpointServiceClient, *http.Client) {
	client := runtimeHTTPClient()
	return agentv1connect.NewRuntimeEndpointServiceClient(connect.NewClient(connecthttp.NewTransport(client, "http://runtime-agent"))), client
}

// SetEndpoint adds or replaces a runtime endpoint declaration.
func SetEndpoint(ctx context.Context, endpoint *codespacev1.RuntimeEndpoint) error {
	remote, client := endpointClient()
	defer client.CloseIdleConnections()
	_, err := remote.Set(ctx, &agentv1.RuntimeEndpointServiceSetRequest{
		Endpoint: endpoint,
	})
	return err
}

// DeleteEndpoint removes a runtime endpoint declaration.
func DeleteEndpoint(ctx context.Context, endpointID string) error {
	remote, client := endpointClient()
	defer client.CloseIdleConnections()
	_, err := remote.Delete(ctx, &agentv1.RuntimeEndpointServiceDeleteRequest{EndpointId: endpointID})
	return err
}

// ListEndpoints returns the current runtime declarations ordered by port.
func ListEndpoints(ctx context.Context) ([]*codespacev1.RuntimeEndpoint, error) {
	remote, client := endpointClient()
	defer client.CloseIdleConnections()
	response, err := remote.List(ctx, &agentv1.RuntimeEndpointServiceListRequest{})
	if err != nil {
		return nil, err
	}
	return response.Endpoints, nil
}
