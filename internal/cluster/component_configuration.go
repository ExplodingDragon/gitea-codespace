// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"fmt"
	"slices"

	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	configpkg "gitea.dev/codespace/internal/config"
)

const (
	gatewayHTTPListen      = ":8080"
	gatewaySSHListen       = ":2222"
	gatewayHTTPPort        = int32(8080)
	gatewaySSHPort         = int32(2222)
	gatewayHTTPServicePort = int32(80)
	gatewaySSHServicePort  = int32(22)
	cacheServicePort       = int32(443)
)

func siteComponentReferences(spec *api.GiteaSiteSpec, role string) []api.ResourceReference {
	switch role {
	case configpkg.RoleGateway:
		return []api.ResourceReference{spec.Gateway}
	case configpkg.RoleImageMirror:
		return spec.ImageMirrors
	case configpkg.RoleBuildCache:
		return spec.BuildCaches
	default:
		return nil
	}
}

func gatewayComponentConfig(component *api.CodespaceComponent) (configpkg.GatewayConfig, error) {
	if component.Spec.Role != configpkg.RoleGateway || component.Spec.Gateway == nil || component.Spec.Cache != nil {
		return configpkg.GatewayConfig{}, fmt.Errorf("component %s is not a Gateway", component.Name)
	}
	spec := component.Spec.Gateway
	handshakeTimeout, err := configpkg.ParseComponentDuration(spec.SSH.HandshakeTimeout, "gateway SSH handshake timeout")
	if err != nil {
		return configpkg.GatewayConfig{}, err
	}
	failureWindow, err := configpkg.ParseComponentDuration(spec.SSH.Auth.FailureWindow, "gateway SSH authentication failure window")
	if err != nil {
		return configpkg.GatewayConfig{}, err
	}
	ttl, err := configpkg.ParseComponentDuration(spec.Sessions.TTL, "gateway session lifetime")
	if err != nil {
		return configpkg.GatewayConfig{}, err
	}
	idleTimeout, err := configpkg.ParseComponentDuration(spec.Sessions.IdleTimeout, "gateway session idle timeout")
	if err != nil {
		return configpkg.GatewayConfig{}, err
	}
	revalidateInterval, err := configpkg.ParseComponentDuration(spec.Sessions.RevalidateInterval, "gateway session revalidation interval")
	if err != nil {
		return configpkg.GatewayConfig{}, err
	}
	config := configpkg.GatewayConfig{
		HTTP: configpkg.GatewayHTTPConfig{Listen: gatewayHTTPListen, PublicURL: spec.EndpointBaseURL, TrustedProxyCIDRs: slices.Clone(spec.TrustedProxyCIDRs)},
		SSH: configpkg.GatewaySSHConfig{
			Listen: gatewaySSHListen, PublicAddr: spec.SSHExternalAddress, HandshakeTimeout: handshakeTimeout,
			MaxChannelsPerConnection: int(spec.SSH.MaxChannelsPerConnection),
			Auth: configpkg.GatewaySSHAuthConfig{
				MaxAttemptsPerIP: int(spec.SSH.Auth.MaxAttemptsPerIP), MaxAttemptsPerCodespace: int(spec.SSH.Auth.MaxAttemptsPerCodespace),
				MaxAttemptsPerIPCodespace: int(spec.SSH.Auth.MaxAttemptsPerIPCodespace), MaxAttemptsPerPublicKey: int(spec.SSH.Auth.MaxAttemptsPerPublicKey), FailureWindow: failureWindow,
			},
		},
		Sessions: configpkg.GatewaySessionConfig{
			TTL: ttl, IdleTimeout: idleTimeout, RevalidateInterval: revalidateInterval,
			MaxPerCodespace: int(spec.Sessions.MaxPerCodespace), MaxPerUser: int(spec.Sessions.MaxPerUser),
		},
		Limits: configpkg.GatewayLimitsConfig{
			MaxInflightTotal: int(spec.Limits.MaxInflightTotal), MaxInflightPerSession: int(spec.Limits.MaxInflightPerSession),
			PublicMaxConnectionsPerEndpoint: int(spec.Limits.PublicMaxConnectionsPerEndpoint), PublicMaxConnectionsPerIP: int(spec.Limits.PublicMaxConnectionsPerIP),
			ValidationMaxInflight: int(spec.Limits.ValidationMaxInflight),
		},
	}
	if err := config.Validate(); err != nil {
		return configpkg.GatewayConfig{}, fmt.Errorf("invalid Gateway configuration: %w", err)
	}
	config.HTTP.PublicURL, _ = configpkg.NormalizeGatewayURL(config.HTTP.PublicURL)
	config.SSH.PublicAddr, _ = configpkg.NormalizeGatewaySSHAddress(config.SSH.PublicAddr)
	return config, nil
}

func componentReplicas(spec *api.CodespaceComponentSpec) int32 {
	if spec.Gateway != nil {
		return spec.Gateway.Replicas
	}
	if spec.Cache != nil && spec.Cache.Enabled {
		return 1
	}
	return 0
}
