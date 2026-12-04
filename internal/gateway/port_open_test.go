// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitea.dev/codespace/internal/runtimeendpoint"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"
)

func TestGatewayOpenPortFromWorkspace(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NotContains(t, r.Header.Get("Cookie"), sessionCookieName)
		_, _ = io.WriteString(w, "application")
	}))
	t.Cleanup(upstream.Close)
	routes := newRouteStore(gatewayTestBackend{address: upstream.Listener.Addr().String()})
	t.Cleanup(routes.Close)
	snapshot := testGatewayRuntime()
	snapshot.Endpoints = append(snapshot.Endpoints,
		endpointSnapshot{EndpointID: "app-3000", Label: "Private"},
		endpointSnapshot{EndpointID: "api-3000", Label: "API"},
		endpointSnapshot{EndpointID: "docs-3000", Label: "Public", Public: true})
	other := snapshot
	other.RuntimeKey, other.ResourceUID = "site-1/43", "22222222-2222-4222-8222-222222222222"
	require.NoError(t, routes.ReplaceSharedGatewayRuntimes([]runtimeSnapshot{snapshot, other}))
	policy, err := newOriginPolicy("https://gateway.example.test:8443")
	require.NoError(t, err)
	workspaceURL, err := runtimeendpoint.WorkspaceURL("https://gateway.example.test:8443", snapshot.ResourceUID)
	require.NoError(t, err)
	directURL, err := runtimeendpoint.EndpointURL(workspaceURL, "app-3000")
	require.NoError(t, err)
	openURL, err := runtimeendpoint.OpenURL(directURL, "app-3000")
	require.NoError(t, err)
	otherWorkspaceURL, err := runtimeendpoint.WorkspaceURL("https://gateway.example.test:8443", other.ResourceUID)
	require.NoError(t, err)
	otherDirectURL, err := runtimeendpoint.EndpointURL(otherWorkspaceURL, "app-3000")
	require.NoError(t, err)
	source, destination := newGatewaySessionRegistry(t), newGatewaySessionRegistry(t)
	control := gatewayHandlerTestControlPlane{endpointDecision: gatewayAccessDecision{Allowed: true}}
	accessConfig := accessConfig{AllowedTTL: time.Minute, MaxInflightTotal: 8, MaxInflightPerSession: 4, ValidationMaxInflight: 4}
	sourceHandler := newHandler(source.sessionRegistry, newAccessController(accessConfig), control, policy, nil, routes)
	destinationHandler := newHandler(destination.sessionRegistry, newAccessController(accessConfig), control, policy, nil, routes)
	token, err := source.Create(openTokenBinding{SiteUID: snapshot.SiteUID, UserID: 42, RuntimeKey: snapshot.RuntimeKey, EndpointID: "workspace"}, time.Now())
	require.NoError(t, err)
	workspaceCookie := &http.Cookie{Name: secureSessionCookieName, Value: token}
	get := func(handler http.Handler, address string, cookie *http.Cookie) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, address, nil)
		if cookie != nil {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := get(sourceHandler, openURL, workspaceCookie)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.Empty(t, response.Result().Cookies())
	// The only credential travels in the form body, never the navigation URL.
	var action, ticket string
	tokenizer := html.NewTokenizer(strings.NewReader(response.Body.String()))
	for tokenizer.Next() != html.ErrorToken {
		token := tokenizer.Token()
		for _, attribute := range token.Attr {
			if token.Data == "form" && attribute.Key == "action" {
				action = attribute.Val
			}
			if token.Data == "input" && attribute.Key == "value" {
				ticket = attribute.Val
			}
		}
	}
	require.ErrorIs(t, tokenizer.Err(), io.EOF)
	require.Equal(t, strings.TrimSuffix(directURL, "/")+runtimeendpoint.SessionPath, action)
	require.NotEmpty(t, ticket)
	require.NotContains(t, action, ticket)
	require.Len(t, source.sessions, 1)
	require.Empty(t, destination.sessions)
	post := func(handler http.Handler, address, origin, credential string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, address, strings.NewReader(url.Values{"ticket": {credential}}.Encode()))
		request.Header.Set("Origin", origin)
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response = post(destinationHandler, action, strings.TrimSuffix(workspaceURL, "/"), ticket)
	require.Equal(t, http.StatusSeeOther, response.Code, response.Body.String())
	require.Equal(t, "/", response.Header().Get("Location"))
	cookies := response.Result().Cookies()
	require.Len(t, cookies, 1)
	require.Empty(t, cookies[0].Domain)
	require.True(t, cookies[0].HttpOnly)
	require.True(t, cookies[0].Secure)
	require.Equal(t, http.StatusOK, get(destinationHandler, directURL, cookies[0]).Code)
	require.Empty(t, destination.Activity(time.Now()).workspaces)
	require.Len(t, source.sessions, 1)
	for _, test := range []struct {
		name, address, origin, credential string
		status                            int
	}{
		{"wrong origin", action, "https://unrelated.example.test", ticket, http.StatusForbidden},
		{"workspace ticket", action, strings.TrimSuffix(workspaceURL, "/"), token, http.StatusUnauthorized},
		{"other endpoint", strings.Replace(action, "app-3000-", "api-3000-", 1), strings.TrimSuffix(workspaceURL, "/"), ticket, http.StatusUnauthorized},
		{"other workspace", strings.TrimSuffix(otherDirectURL, "/") + runtimeendpoint.SessionPath, strings.TrimSuffix(otherWorkspaceURL, "/"), ticket, http.StatusUnauthorized},
		{"unknown route", strings.Replace(action, "app-3000-", "missing-", 1), strings.TrimSuffix(workspaceURL, "/"), ticket, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.status, post(destinationHandler, test.address, test.origin, test.credential).Code)
		})
	}
	expired, ok := source.tickets.open(ticket)
	require.True(t, ok)
	expired.IdleExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	expiredTicket, err := source.tickets.seal(expired)
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, post(destinationHandler, action, strings.TrimSuffix(workspaceURL, "/"), expiredTicket).Code)
	denied := newHandler(destination.sessionRegistry, newAccessController(accessConfig), gatewayHandlerTestControlPlane{}, policy, nil, routes)
	require.Equal(t, http.StatusForbidden, post(denied, action, strings.TrimSuffix(workspaceURL, "/"), ticket).Code)
	response = get(sourceHandler, openURL, nil)
	require.Equal(t, http.StatusSeeOther, response.Code)
	require.Equal(t, directURL, response.Header().Get("Location"))
	publicURL, err := runtimeendpoint.EndpointURL(workspaceURL, "docs-3000")
	require.NoError(t, err)
	publicOpenURL, err := runtimeendpoint.OpenURL(publicURL, "docs-3000")
	require.NoError(t, err)
	response = get(sourceHandler, publicOpenURL, nil)
	require.Equal(t, http.StatusSeeOther, response.Code)
	require.Equal(t, publicURL, response.Header().Get("Location"))
	require.Empty(t, response.Result().Cookies())
}
