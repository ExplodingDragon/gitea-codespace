// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"
	configpkg "gitea.dev/codespace/internal/config"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"google.golang.org/protobuf/proto"
)

func validWorkspaceIdentity(identity *componentv1.WorkspaceSessionIdentity) bool {
	return identity != nil && identity.SessionId != "" && identity.SiteUid != "" && identity.UserId > 0 && identity.RuntimeKey != ""
}

func (t *RuntimeActivityTracker) lookupWorkspaceSession(componentUID string, identity *componentv1.WorkspaceSessionIdentity, now time.Time) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneGatewaysLocked(now)
	uncertain := t.firstReport.IsZero() || now.Sub(t.firstReport) < gatewayPermitTTL
	for key, report := range t.gateways {
		if key.componentUID != componentUID {
			continue
		}
		entry := report.sessions[identity.SessionId]
		if entry == nil || !proto.Equal(entry.Identity, identity) {
			continue
		}
		lastActive := time.UnixMilli(entry.LastActiveUnixMilliseconds)
		if entry.Active {
			if now.Before(report.permitUntil) {
				if report.connected {
					return true, nil
				}
				uncertain = true
				continue
			}
			lastActive = report.reported
		}
		if now.Sub(lastActive) < report.idleTimeout {
			return true, nil
		}
	}
	if uncertain {
		return false, connect.NewError(connect.CodeUnavailable, "workspace session activity is synchronizing")
	}
	return false, nil
}

func (s *ComponentServer) LookupWorkspaceSession(ctx context.Context, request *componentv1.LookupWorkspaceSessionRequest) (*componentv1.LookupWorkspaceSessionResponse, error) {
	component, err := componentIdentityFromContext(ctx, configpkg.RoleGateway)
	if err != nil {
		return nil, err
	}
	identity := request.GetIdentity()
	if !validWorkspaceIdentity(identity) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "workspace session identity is incomplete")
	}
	_, site, err := s.runtimeForGateway(ctx, component, identity.RuntimeKey)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return &componentv1.LookupWorkspaceSessionResponse{}, nil
		}
		return nil, err
	}
	if string(site.UID) != identity.SiteUid {
		return &componentv1.LookupWorkspaceSessionResponse{}, nil
	}
	renewable, err := s.Activity.lookupWorkspaceSession(component.UID, identity, time.Now())
	if err != nil {
		return nil, err
	}
	return &componentv1.LookupWorkspaceSessionResponse{Renewable: renewable}, nil
}
