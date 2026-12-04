// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gateway

import (
	"context"
	"errors"
	"html/template"
	"net"
	"net/http"
	"strings"
	"time"

	"gitea.dev/codespace/internal/runtimeendpoint"
)

var portSessionPage = template.Must(template.New("port-session").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Opening port</title></head><body>
<form method="post" action="{{.Action}}"><input type="hidden" name="ticket" value="{{.Ticket}}"><button type="submit">Continue to application</button></form>
<script nonce="{{.Nonce}}">document.forms[0].submit();</script></body></html>`))

func handleGatewayPortOpen(writer http.ResponseWriter, request *http.Request, sessions *sessionRegistry, routes *routeStore, access *accessController, controlPlane gatewayControlPlaneClient, policy originPolicy) {
	writer.Header().Set("Cache-Control", "no-store")
	// An origin-only referrer policy preserves the Origin of the cross-host form POST.
	writer.Header().Set("Referrer-Policy", "origin")
	if sessions == nil || access == nil || controlPlane == nil {
		writeGatewayError(writer, request, http.StatusServiceUnavailable, "Gateway is starting", "Try again after the Gateway finishes startup.", "gateway is not ready")
		return
	}
	binding, ok := routes.bindingForRequest(request, policy)
	if !ok {
		writeGatewayNotFound(writer, request, "Codespace port")
		return
	}
	host, _ := policy.bindingForRequest(request)
	workspaceURL, err := runtimeendpoint.WorkspaceURL(gatewayOriginFromAuthority(policy.Scheme, net.JoinHostPort(policy.Domain, policy.Port)), host.resourceUID)
	if err != nil {
		writeGatewayNotFound(writer, request, "Codespace port")
		return
	}
	completing := request.URL.Path == runtimeendpoint.SessionPath
	endpointID := strings.TrimPrefix(request.URL.Path, runtimeendpoint.OpenPathPrefix)
	if completing {
		endpointID = binding.endpointID
		if request.Method != http.MethodPost || endpointID == runtimeendpoint.WorkspaceEndpointID || !gatewayOriginMatches(request.Header.Values("Origin"), strings.TrimSuffix(workspaceURL, "/")) {
			writeGatewayError(writer, request, http.StatusForbidden, "Port session rejected", "Open this port from its Codespace workspace.", "invalid port session source")
			return
		}
	} else if request.Method != http.MethodGet || binding.endpointID != runtimeendpoint.WorkspaceEndpointID || endpointID == runtimeendpoint.WorkspaceEndpointID || !isGatewayAuthenticatedSourceAllowed(request, policy) {
		writeGatewayNotFound(writer, request, "Codespace port")
		return
	}
	route, found := routes.Get(binding.runtimeKey, endpointID)
	if !found {
		writeGatewayError(writer, request, http.StatusNotFound, "Port is unavailable", "The port is not published yet or has been removed. Refresh the port list and try again.", "gateway port route unavailable")
		return
	}
	directURL, err := runtimeendpoint.EndpointURL(workspaceURL, endpointID)
	if err != nil {
		writeGatewayNotFound(writer, request, "Codespace port")
		return
	}
	reservation, limitStatus := access.ReserveRequest()
	if limitStatus != 0 {
		writeGatewayError(writer, request, http.StatusServiceUnavailable, "Gateway is busy", "Try opening the port again shortly.", "gateway capacity unavailable")
		return
	}
	defer reservation.Release()
	if route.Public {
		http.Redirect(writer, request, directURL, http.StatusSeeOther)
		return
	}

	var session gatewaySession
	if completing {
		request.Body = http.MaxBytesReader(writer, request.Body, 8*1024)
		if err := request.ParseForm(); err != nil || len(request.PostForm["ticket"]) != 1 {
			writeGatewayError(writer, request, http.StatusBadRequest, "Port session rejected", "Open the port again from its workspace.", "invalid port session form")
			return
		}
		session, ok, _, err = sessions.ResolveAny(request.Context(), []string{request.PostForm.Get("ticket")}, binding.runtimeKey, endpointID, time.Now(), nil)
	} else {
		var ambiguous bool
		session, ok, ambiguous, err = sessions.ResolveAny(request.Context(), gatewaySessionIDsFromRequest(request, policy), binding.runtimeKey, runtimeendpoint.WorkspaceEndpointID, time.Now(), controlPlane.LookupWorkspaceSession)
		if ambiguous {
			writeGatewayError(writer, request, http.StatusUnauthorized, "Session is ambiguous", "Open the Codespace again from Gitea.", "gateway session is ambiguous")
			return
		}
	}
	if err != nil {
		writeGatewayError(writer, request, http.StatusServiceUnavailable, "Session is unavailable", "The Gateway cannot confirm this session right now. Try again shortly.", "port session lookup failed")
		return
	}
	if !ok {
		if !completing {
			// The target's existing browser login flow authorizes this port, not the IDE.
			http.Redirect(writer, request, directURL, http.StatusSeeOther)
		} else {
			writeGatewayError(writer, request, http.StatusUnauthorized, "Port session expired", "Open the port again from its workspace.", "invalid port session ticket")
		}
		return
	}
	if session.siteUID != route.SiteUID {
		writeGatewayError(writer, request, http.StatusForbidden, "Port session rejected", "The port belongs to a different Codespace site.", "gateway port site mismatch")
		return
	}
	if !completing && !authorizePortOpen(writer, request, access, controlPlane, session, runtimeendpoint.WorkspaceEndpointID) {
		return
	}
	if !authorizePortOpen(writer, request, access, controlPlane, session, endpointID) {
		return
	}
	portBinding := openTokenBinding{SiteUID: session.siteUID, UserID: session.userID, RuntimeKey: session.runtimeKey, EndpointID: endpointID}
	if completing {
		token, err := sessions.CreateReplacingAny(portBinding, gatewaySessionIDsFromRequest(request, policy), time.Now())
		if err != nil {
			status := http.StatusServiceUnavailable
			hint := "Try opening the port again from its workspace."
			if errors.Is(err, errGatewaySessionLimitReached) {
				status = http.StatusTooManyRequests
				hint = "This Codespace or user has reached its Gateway session limit."
			} else if errors.Is(err, errGatewaySessionAmbiguous) {
				status = http.StatusUnauthorized
			}
			writeGatewayError(writer, request, status, "Port session is unavailable", hint, "port session creation failed")
			return
		}
		setGatewaySessionCookie(writer, token, policy)
		http.Redirect(writer, request, "/", http.StatusSeeOther)
		return
	}
	// The short-lived ticket is portable across replicas. Only the destination
	// registers a session, so opening a tab does not reserve a second session here.
	id, err := newGatewaySessionID()
	if err != nil {
		writeGatewayError(writer, request, http.StatusServiceUnavailable, "Port session is unavailable", "Try opening the port again.", "port session ID unavailable")
		return
	}
	now := time.Now()
	ticket, err := sessions.issueTicket(&gatewaySession{id: id, siteUID: session.siteUID, userID: session.userID, runtimeKey: session.runtimeKey, endpointID: endpointID, created: now, expires: now.Add(sessions.ttl)}, now)
	if err != nil {
		writeGatewayError(writer, request, http.StatusServiceUnavailable, "Port session is unavailable", "Try opening the port again.", "port session ticket unavailable")
		return
	}
	targetOrigin := strings.TrimSuffix(directURL, "/")
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+id+"'; form-action "+targetOrigin+"; base-uri 'none'; frame-ancestors 'none'")
	_ = portSessionPage.Execute(writer, struct{ Action, Ticket, Nonce string }{targetOrigin + runtimeendpoint.SessionPath, ticket, id})
}

func authorizePortOpen(writer http.ResponseWriter, request *http.Request, access *accessController, controlPlane gatewayControlPlaneClient, session gatewaySession, endpointID string) bool {
	decision, full, err := access.validateEndpointSession(request.Context(), session.siteUID, session.userID, session.runtimeKey, endpointID, time.Now(), func(ctx context.Context) (gatewayAccessDecision, error) {
		return controlPlane.RevalidateEndpointSession(ctx, session.siteUID, session.userID, session.runtimeKey, endpointID)
	})
	if err != nil || full {
		writeGatewayError(writer, request, http.StatusServiceUnavailable, "Authorization is unavailable", "Try opening the port again shortly.", "port authorization unavailable")
		return false
	}
	if !decision.Allowed {
		writeGatewayError(writer, request, http.StatusForbidden, "Port access denied", "This Codespace port is not available for your session.", decision.DeniedCategory)
		return false
	}
	return true
}
