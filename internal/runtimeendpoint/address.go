// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runtimeendpoint

import (
	"fmt"
	"net/url"
	"strings"
)

const (
	WebURLEnvironment = "CODESPACE_WEB_URL"
	OpenPathPrefix    = "/.gitea-codespace/ports/"
	SessionPath       = "/.gitea-codespace/port-session"
)

// WorkspaceURL uses the same public origin for metadata and runtime commands.
func WorkspaceURL(gatewayURL, resourceUID string) (string, error) {
	address, err := parseOrigin(gatewayURL)
	if err != nil {
		return "", err
	}
	address.Host = strings.ReplaceAll(resourceUID, "-", "") + "." + address.Host
	return address.String(), nil
}

// EndpointURL returns an endpoint's public address on the workspace gateway.
func EndpointURL(workspaceURL, endpointID string) (string, error) {
	address, err := parseOrigin(workspaceURL)
	if err != nil {
		return "", err
	}
	if endpointID != WorkspaceEndpointID {
		address.Host = endpointID + "-" + address.Host
	}
	return address.String(), nil
}

// OpenURL derives the entry from an authoritative endpoint address.
func OpenURL(direct, endpointID string) (string, error) {
	address, err := parseOrigin(direct)
	if err != nil {
		return "", err
	}
	prefix := endpointID + "-"
	if !strings.HasPrefix(address.Host, prefix) {
		return "", fmt.Errorf("endpoint address does not match its ID")
	}
	address.Host = strings.TrimPrefix(address.Host, prefix)
	address.Path = OpenPathPrefix + endpointID
	return address.String(), nil
}

func parseOrigin(value string) (*url.URL, error) {
	address, err := url.Parse(value)
	if err != nil || (address.Scheme != "http" && address.Scheme != "https") || address.Host == "" || address.User != nil || address.RawQuery != "" || address.Fragment != "" || (address.Path != "" && address.Path != "/") {
		return nil, fmt.Errorf("workspace gateway address is unavailable or invalid")
	}
	address.Path = "/"
	return address, nil
}
