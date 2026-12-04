// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"github.com/stretchr/testify/require"
)

func TestEndpointCommands(t *testing.T) {
	var endpoints []*codespacev1.RuntimeEndpoint
	list := func(context.Context) ([]*codespacev1.RuntimeEndpoint, error) { return endpoints, nil }
	set := func(_ context.Context, endpoint *codespacev1.RuntimeEndpoint) error {
		address, err := runtimeendpoint.EndpointURL("https://workspace.example.com:8443/", endpoint.EndpointId)
		if err != nil {
			return err
		}
		endpoint.Url = address
		endpoints = slices.DeleteFunc(endpoints, func(item *codespacev1.RuntimeEndpoint) bool { return item.EndpointId == endpoint.EndpointId })
		endpoints = append(endpoints, endpoint)
		return nil
	}
	remove := func(_ context.Context, id string) error {
		endpoints = slices.DeleteFunc(endpoints, func(endpoint *codespacev1.RuntimeEndpoint) bool { return endpoint.EndpointId == id })
		return nil
	}
	run := func(args ...string) (string, error) {
		command := newEndpointCommandWithRun(list, set, remove)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs(args)
		err := command.Execute()
		return output.String(), err
	}
	output, err := run("set", "3000", "--label", "Web", "--public", "--format", "json")
	require.NoError(t, err)
	var result struct {
		Version   int
		Endpoints []struct {
			ID, Visibility, URL string
			OpenURL             string `json:"open_url"`
		}
	}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	require.Equal(t, 1, result.Version)
	require.Len(t, result.Endpoints, 1)
	require.Equal(t, "port-3000", result.Endpoints[0].ID)
	require.Equal(t, "public", result.Endpoints[0].Visibility)
	require.Equal(t, "https://port-3000-workspace.example.com:8443/", result.Endpoints[0].URL)
	require.Equal(t, "https://workspace.example.com:8443/.gitea-codespace/ports/port-3000", result.Endpoints[0].OpenURL)
	output, err = run("url", "3000")
	require.NoError(t, err)
	require.Equal(t, result.Endpoints[0].OpenURL+"\n", output)
	output, err = run("url", "port-3000", "--direct")
	require.NoError(t, err)
	require.Equal(t, result.Endpoints[0].URL+"\n", output)
	_, err = run("set", "3000", "--label", "Renamed")
	require.NoError(t, err)
	require.True(t, endpoints[0].Public)
	_, err = run("set", "3000", "--public=false")
	require.NoError(t, err)
	require.Equal(t, "Renamed", endpoints[0].Label)
	require.False(t, endpoints[0].Public)
	serviceID := runtimeendpoint.ServicePortEndpointID("app", 3000)
	require.NoError(t, set(t.Context(), &codespacev1.RuntimeEndpoint{EndpointId: serviceID, Port: 3000, Label: "Compose"}))
	_, err = run("set", "3000", "--label", "Ambiguous")
	require.ErrorContains(t, err, "matches multiple services")
	_, err = run("set", serviceID, "--label", "Service", "--public")
	require.NoError(t, err)
	require.Equal(t, "Renamed", endpoints[0].Label)
	require.Equal(t, "Service", endpoints[1].Label)
	_, err = run("delete", serviceID)
	require.NoError(t, err)
	require.Len(t, endpoints, 1)
	require.Equal(t, "port-3000", endpoints[0].EndpointId)
}
