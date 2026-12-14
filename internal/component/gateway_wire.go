// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package component

import (
	"fmt"
	"slices"
	"time"

	configpkg "gitea.dev/codespace/internal/config"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
)

// GatewayConfigToProto projects the validated Manager configuration onto the control stream.
func GatewayConfigToProto(config configpkg.GatewayConfig) *componentv1.GatewayConfigurationSnapshot {
	return &componentv1.GatewayConfigurationSnapshot{
		HttpListen: config.HTTP.Listen, PublicUrl: config.HTTP.PublicURL, SshListen: config.SSH.Listen, SshPublicAddress: config.SSH.PublicAddr,
		TrustedProxyCidrs:                slices.Clone(config.HTTP.TrustedProxyCIDRs),
		SessionTtlMilliseconds:           config.Sessions.TTL.ToStdlib().Milliseconds(),
		SessionIdleTimeoutMilliseconds:   config.Sessions.IdleTimeout.ToStdlib().Milliseconds(),
		RevalidateIntervalMilliseconds:   config.Sessions.RevalidateInterval.ToStdlib().Milliseconds(),
		MaxSessionsPerCodespace:          int32(config.Sessions.MaxPerCodespace),
		MaxSessionsPerUser:               int32(config.Sessions.MaxPerUser),
		MaxInflight:                      int32(config.Limits.MaxInflightTotal),
		MaxInflightPerSession:            int32(config.Limits.MaxInflightPerSession),
		MaxChannelsPerSshConnection:      int32(config.SSH.MaxChannelsPerConnection),
		SshHandshakeTimeoutMilliseconds:  config.SSH.HandshakeTimeout.ToStdlib().Milliseconds(),
		SshAuthMaxAttemptsPerIp:          int32(config.SSH.Auth.MaxAttemptsPerIP),
		SshAuthMaxAttemptsPerCodespace:   int32(config.SSH.Auth.MaxAttemptsPerCodespace),
		SshAuthMaxAttemptsPerIpCodespace: int32(config.SSH.Auth.MaxAttemptsPerIPCodespace),
		SshAuthMaxAttemptsPerPublicKey:   int32(config.SSH.Auth.MaxAttemptsPerPublicKey),
		SshAuthFailureWindowMilliseconds: config.SSH.Auth.FailureWindow.ToStdlib().Milliseconds(),
		PublicMaxConnectionsPerEndpoint:  int32(config.Limits.PublicMaxConnectionsPerEndpoint),
		PublicMaxConnectionsPerIp:        int32(config.Limits.PublicMaxConnectionsPerIP),
		ValidationMaxInflight:            int32(config.Limits.ValidationMaxInflight),
	}
}

// GatewayConfigFromProto validates the received settings before opening listeners.
func GatewayConfigFromProto(value *componentv1.GatewayConfigurationSnapshot) (configpkg.GatewayConfig, error) {
	if value == nil {
		return configpkg.GatewayConfig{}, fmt.Errorf("gateway configuration is missing")
	}
	config := configpkg.GatewayConfig{
		HTTP: configpkg.GatewayHTTPConfig{
			Listen: value.HttpListen, PublicURL: value.PublicUrl,
			TrustedProxyCIDRs: slices.Clone(value.TrustedProxyCidrs),
		},
		SSH: configpkg.GatewaySSHConfig{
			Listen: value.SshListen, PublicAddr: value.SshPublicAddress,
			HandshakeTimeout:         configpkg.Duration(time.Duration(value.SshHandshakeTimeoutMilliseconds) * time.Millisecond),
			MaxChannelsPerConnection: int(value.MaxChannelsPerSshConnection),
			Auth: configpkg.GatewaySSHAuthConfig{
				MaxAttemptsPerIP:          int(value.SshAuthMaxAttemptsPerIp),
				MaxAttemptsPerCodespace:   int(value.SshAuthMaxAttemptsPerCodespace),
				MaxAttemptsPerIPCodespace: int(value.SshAuthMaxAttemptsPerIpCodespace),
				MaxAttemptsPerPublicKey:   int(value.SshAuthMaxAttemptsPerPublicKey),
				FailureWindow:             configpkg.Duration(time.Duration(value.SshAuthFailureWindowMilliseconds) * time.Millisecond),
			},
		},
		Sessions: configpkg.GatewaySessionConfig{
			TTL:                configpkg.Duration(time.Duration(value.SessionTtlMilliseconds) * time.Millisecond),
			IdleTimeout:        configpkg.Duration(time.Duration(value.SessionIdleTimeoutMilliseconds) * time.Millisecond),
			RevalidateInterval: configpkg.Duration(time.Duration(value.RevalidateIntervalMilliseconds) * time.Millisecond),
			MaxPerCodespace:    int(value.MaxSessionsPerCodespace), MaxPerUser: int(value.MaxSessionsPerUser),
		},
		Limits: configpkg.GatewayLimitsConfig{
			MaxInflightTotal: int(value.MaxInflight), MaxInflightPerSession: int(value.MaxInflightPerSession),
			PublicMaxConnectionsPerEndpoint: int(value.PublicMaxConnectionsPerEndpoint),
			PublicMaxConnectionsPerIP:       int(value.PublicMaxConnectionsPerIp),
			ValidationMaxInflight:           int(value.ValidationMaxInflight),
		},
	}
	if err := config.Validate(); err != nil {
		return configpkg.GatewayConfig{}, fmt.Errorf("invalid Gateway configuration snapshot: %w", err)
	}
	return config, nil
}
