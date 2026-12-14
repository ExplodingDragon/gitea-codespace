// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"gitea.dev/codespace/internal/runtimeidentity"
)

const gatewayAgentEndpointHost = "runtime.endpoint"

type gatewayProxyResponseContext struct {
	externalScheme string
	externalHost   string
	upstreamHost   string
	logContext     context.Context
	logAttrs       []slog.Attr
}

type gatewayProxyRequestContext struct {
	runtimeKey     string
	endpointID     string
	access         string
	userID         int64
	externalScheme string
	externalHost   string
}

const (
	proxyHeaderCodespaceID = "X-Gitea-Codespace-ID"
	proxyHeaderEndpointID  = "X-Gitea-Codespace-Endpoint-ID"
	proxyHeaderAccess      = "X-Gitea-Codespace-Access"
	proxyHeaderUserID      = "X-Gitea-Codespace-User-ID"

	sessionCookieName        = "gitea_codespace_session"
	secureSessionCookieName  = "__Host-gitea_codespace_session"
	returnToCookieName       = "gitea_codespace_return_to"
	secureReturnToCookieName = "__Host-gitea_codespace_return_to"
)

func proxyGatewayEndpoint(
	writer http.ResponseWriter,
	request *http.Request,
	routes *routeStore,
	route endpointRoute,
	proxyContext gatewayProxyRequestContext,
) {
	logAttrs := gatewayProxyLogAttrs(request, route, proxyContext)
	upstreamHost := gatewayAgentEndpointHost
	target := &url.URL{Scheme: "http", Host: upstreamHost}
	proxy := &httputil.ReverseProxy{}
	transport, err := routes.Transport(route)
	if err != nil {
		attrs := append([]slog.Attr{}, logAttrs...)
		attrs = append(attrs, slog.String("stage", "route_lookup"), slog.Int("status_code", http.StatusBadGateway), slog.Any("error", err))
		gatewayLog(request.Context(), slog.LevelError, "gateway_proxy_failed", attrs...)
		writeGatewayError(writer, request, http.StatusBadGateway, "Endpoint is unavailable", "The runtime endpoint route is unavailable.", "gateway upstream unavailable")
		return
	}
	proxy.Transport = transport
	proxy.Rewrite = func(proxyRequest *httputil.ProxyRequest) {
		proxyRequest.Out.URL.Scheme = target.Scheme
		proxyRequest.Out.URL.Host = target.Host
		proxyRequest.Out.Host = firstNonEmpty(proxyContext.externalHost, proxyRequest.In.Host)
		prepareGatewayProxyRequest(proxyRequest.Out, proxyContext)
	}
	proxy.ModifyResponse = func(response *http.Response) error {
		normalizeGatewayProxyResponse(response.Header, gatewayProxyResponseContext{
			externalScheme: proxyContext.externalScheme,
			externalHost:   proxyContext.externalHost,
			upstreamHost:   upstreamHost,
			logContext:     request.Context(),
			logAttrs:       logAttrs,
		})
		return nil
	}
	proxy.ErrorHandler = func(writer http.ResponseWriter, request *http.Request, err error) {
		if cause := context.Cause(request.Context()); cause != nil {
			if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
				return
			}
			if !errors.Is(err, cause) {
				err = errors.Join(err, cause)
			}
		}
		stage := gatewayUpstreamStage(err, "proxy_stream")
		statusCode := http.StatusBadGateway
		if code := connect.CodeOf(err); stage == "ticket_issue" && (code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded || errors.Is(err, context.DeadlineExceeded)) {
			statusCode = http.StatusServiceUnavailable
		}
		attrs := append([]slog.Attr{}, logAttrs...)
		attrs = append(attrs,
			slog.String("stage", stage),
			slog.Int("status_code", statusCode),
			slog.Any("error", err),
		)
		if target, ok := gatewayUpstreamTarget(err); ok {
			attrs = append(attrs, slog.GroupAttrs("issued_target", gatewayRuntimeLogAttrs(target)...))
		}
		gatewayLog(request.Context(), slog.LevelError, "gateway_proxy_failed", attrs...)
		title := "Endpoint is unavailable"
		message := "Codespace Gateway could not connect to the runtime endpoint. The service may still be starting."
		category := "gateway upstream unavailable"
		if statusCode == http.StatusServiceUnavailable {
			title = "Authorization is temporarily unavailable"
			message = "Codespace Gateway cannot obtain runtime access authorization right now. Try again shortly."
			category = "gateway authorization unavailable"
		} else if route.EndpointID == runtimeendpoint.WorkspaceEndpointID {
			title = "Workspace is unavailable"
			message = "Codespace Gateway could not connect to the Web IDE. The Provider may still be starting or may have exited."
		}
		writeGatewayError(writer, request, statusCode, title, message, category)
	}
	proxy.ServeHTTP(writer, request)
}

func prepareGatewayProxyRequest(request *http.Request, proxyContext gatewayProxyRequestContext) {
	header := request.Header
	header.Del(proxyHeaderCodespaceID)
	header.Del(proxyHeaderEndpointID)
	header.Del(proxyHeaderAccess)
	header.Del(proxyHeaderUserID)
	header.Del("Forwarded")
	header.Del("X-Forwarded-For")
	header.Del("X-Forwarded-Proto")
	header.Del("X-Forwarded-Host")
	rebuildGatewayProxyCookieHeader(request)

	if _, id, valid := runtimeidentity.Parse(proxyContext.runtimeKey); valid {
		header.Set(proxyHeaderCodespaceID, formatInt64(id))
	}
	header.Set(proxyHeaderEndpointID, proxyContext.endpointID)
	header.Set(proxyHeaderAccess, proxyContext.access)
	if proxyContext.userID > 0 {
		header.Set(proxyHeaderUserID, formatInt64(proxyContext.userID))
	}
	host := firstNonEmpty(proxyContext.externalHost, request.Host)
	port := (&url.URL{Host: host}).Port()
	if port == "" {
		port = defaultProxyPort(proxyContext.externalScheme)
	}
	header.Set("X-Forwarded-For", gatewayPeerIP(request))
	header.Set("X-Forwarded-Proto", proxyContext.externalScheme)
	header.Set("X-Forwarded-Host", host)
	// Upstreams use this port with Host to validate WebSocket origins.
	header.Set("X-Forwarded-Port", port)
}

func rebuildGatewayProxyCookieHeader(request *http.Request) {
	cookies := parseGatewayProxyRequestCookies(request.Header.Values("Cookie"))
	values := make([]string, 0, len(cookies))
	for _, cookie := range cookies {
		if isGatewayReservedCookieName(cookie.Name) {
			continue
		}
		values = append(values, cookie.String())
	}
	if len(values) == 0 {
		request.Header.Del("Cookie")
		return
	}
	request.Header.Set("Cookie", strings.Join(values, "; "))
}

func parseGatewayProxyRequestCookies(headers []string) []*http.Cookie {
	cookies := make([]*http.Cookie, 0)
	for _, header := range headers {
		for _, part := range strings.Split(header, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if name, _, ok := strings.Cut(part, "="); !ok || strings.TrimSpace(name) == "" {
				continue
			}
			parsed, err := http.ParseCookie(part)
			if err != nil || len(parsed) != 1 {
				continue
			}
			cookies = append(cookies, parsed[0])
		}
	}
	return cookies
}

func isGatewayReservedCookieName(name string) bool {
	switch name {
	case sessionCookieName,
		secureSessionCookieName,
		returnToCookieName,
		secureReturnToCookieName:
		return true
	default:
		return false
	}
}

func normalizeGatewayProxyResponse(header http.Header, proxyContext gatewayProxyResponseContext) {
	rebuildGatewayProxySetCookieHeaders(header, proxyContext)
	if location := header.Get("Location"); location != "" {
		header.Set("Location", rewriteGatewayProxyLocation(location, proxyContext))
	}
}

func rebuildGatewayProxySetCookieHeaders(header http.Header, proxyContext gatewayProxyResponseContext) {
	values := header.Values("Set-Cookie")
	if len(values) == 0 {
		return
	}
	header.Del("Set-Cookie")
	for _, value := range values {
		cookie, ok := normalizeGatewayProxySetCookie(value, proxyContext)
		if !ok {
			continue
		}
		header.Add("Set-Cookie", cookie.String())
	}
}

func normalizeGatewayProxySetCookie(value string, proxyContext gatewayProxyResponseContext) (*http.Cookie, bool) {
	hadInvalidSameSite := hasInvalidGatewayProxySameSite(value)
	cookie, err := http.ParseSetCookie(value)
	if err != nil {
		attrs := append([]slog.Attr{}, proxyContext.logAttrs...)
		attrs = append(attrs, slog.String("stage", "response_rewrite"), slog.String("reason", "set_cookie_parse_failed"))
		gatewayLog(proxyContext.logContext, slog.LevelWarn, "gateway_response_header_dropped", attrs...)
		return nil, false
	}
	if isGatewayReservedCookieName(cookie.Name) {
		return nil, false
	}
	cookie.Domain = ""
	cookie.Raw = ""
	cookie.RawExpires = ""
	cookie.Unparsed = nil
	if !isValidGatewayProxyCookiePath(cookie.Path) {
		cookie.Path = "/"
	}
	if strings.HasPrefix(cookie.Name, "__Host-") {
		cookie.Path = "/"
	}
	if hadInvalidSameSite {
		cookie.SameSite = http.SameSiteLaxMode
	}
	if isGatewayProxyHTTPS(proxyContext) {
		cookie.Secure = true
	} else if !isGatewayProxyCookieAllowedOnHTTP(cookie) {
		return nil, false
	}
	if err := cookie.Valid(); err != nil {
		attrs := append([]slog.Attr{}, proxyContext.logAttrs...)
		attrs = append(attrs,
			slog.String("stage", "response_rewrite"),
			slog.String("reason", "set_cookie_validation_failed"),
			slog.String("cookie_name", boundedGatewayLogValue(cookie.Name, gatewayLogHeaderLimit)),
		)
		gatewayLog(proxyContext.logContext, slog.LevelWarn, "gateway_response_header_dropped", attrs...)
		return nil, false
	}
	return cookie, true
}

func hasInvalidGatewayProxySameSite(value string) bool {
	parts := strings.Split(value, ";")
	for _, attribute := range parts[1:] {
		name, attrValue, ok := strings.Cut(strings.TrimSpace(attribute), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "samesite") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(attrValue)) {
		case "strict", "lax", "none":
			return false
		default:
			return true
		}
	}
	return false
}

func isValidGatewayProxyCookiePath(path string) bool {
	if path == "" {
		return false
	}
	if !strings.HasPrefix(path, "/") {
		return false
	}
	return !strings.ContainsFunc(path, func(r rune) bool {
		return r < 0x20 || r == 0x7f || r == ';'
	})
}

func isGatewayProxyHTTPS(proxyContext gatewayProxyResponseContext) bool {
	return strings.EqualFold(strings.TrimSpace(proxyContext.externalScheme), "https")
}

func isGatewayProxyCookieAllowedOnHTTP(cookie *http.Cookie) bool {
	if cookie.Partitioned {
		return false
	}
	if cookie.SameSite == http.SameSiteNoneMode {
		return false
	}
	if strings.HasPrefix(cookie.Name, "__Host-") || strings.HasPrefix(cookie.Name, "__Secure-") {
		return false
	}
	return true
}

func rewriteGatewayProxyLocation(location string, proxyContext gatewayProxyResponseContext) string {
	parsed, err := url.Parse(location)
	if err != nil || parsed.Host == "" {
		return location
	}
	if !sameGatewayProxyAuthority(parsed.Host, parsed.Scheme, proxyContext.upstreamHost, "http") {
		return location
	}
	parsed.Scheme = proxyContext.externalScheme
	parsed.Host = proxyContext.externalHost
	return parsed.String()
}

func sameGatewayProxyAuthority(leftHost, leftScheme, rightHost, rightScheme string) bool {
	left, ok := canonicalGatewayProxyAuthority(leftHost, firstNonEmpty(leftScheme, rightScheme))
	if !ok {
		return false
	}
	right, ok := canonicalGatewayProxyAuthority(rightHost, rightScheme)
	return ok && left == right
}

func canonicalGatewayProxyAuthority(hostValue, scheme string) (string, bool) {
	hostValue = strings.TrimSpace(hostValue)
	if hostValue == "" || strings.HasSuffix(hostValue, ".") {
		return "", false
	}
	host, port, err := net.SplitHostPort(hostValue)
	if err != nil {
		host = hostValue
		if strings.HasSuffix(host, ".") {
			return "", false
		}
		if strings.HasPrefix(host, "[") {
			end := strings.LastIndex(host, "]")
			if end < 0 {
				return "", false
			}
			host = host[1:end]
			if len(hostValue) > end+1 && strings.HasPrefix(hostValue[end+1:], ":") {
				port = strings.TrimPrefix(hostValue[end+1:], ":")
			}
		}
	}
	if strings.HasSuffix(host, ".") {
		return "", false
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return "", false
	}
	if port == "" {
		port = defaultProxyPort(scheme)
	}
	if port == "" {
		return host, true
	}
	return net.JoinHostPort(host, port), true
}

func defaultProxyPort(scheme string) string {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func formatInt64(value int64) string {
	return strconv.FormatInt(value, 10)
}
