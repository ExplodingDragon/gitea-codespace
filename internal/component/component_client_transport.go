// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package component

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	identitypkg "gitea.dev/codespace/internal/identity"
	"gitea.dev/codespace/internal/rpc/component/v1/componentv1connect"
	"gitea.dev/codespace/internal/transport"
)

// ManagerConnection owns one component's authenticated connection to Manager.
// Gateway also reuses Certificates for its Agent mTLS client connections.
type ManagerConnection struct {
	Service      componentv1connect.ComponentServiceClient
	Certificates *transport.FileCertificates
	httpClient   *http.Client
}

// A control stream pins an HTTP/2 connection to a Manager and a pair of
// certificates. Reconnect with a fresh pool; Agent traffic has its own pool.
type managerTransport struct {
	certificates *transport.FileCertificates
	mu           sync.Mutex
	current      *http.Transport
}

func (t *managerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	control := req.URL.Path == componentv1connect.ComponentServiceGatewayControlProcedure || req.URL.Path == componentv1connect.ComponentServiceCacheControlProcedure
	t.mu.Lock()
	current := t.current
	if control {
		t.current = current.Clone()
		current.CloseIdleConnections()
		current = t.current
	}
	t.mu.Unlock()
	if !control {
		resp, err := current.RoundTrip(req)
		if resp != nil && (resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusMisdirectedRequest) {
			t.mu.Lock()
			if current == t.current {
				t.current = current.Clone()
			}
			t.mu.Unlock()
			current.CloseIdleConnections()
		}
		return resp, err
	}
	cert, roots, err := t.certificates.Load()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := current.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &managerControlBody{ReadCloser: resp.Body, stop: cancel}
	expires := cert.Leaf.NotAfter
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) != 0 && resp.TLS.PeerCertificates[0].NotAfter.Before(expires) {
		expires = resp.TLS.PeerCertificates[0].NotAfter
	}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		deadline := time.NewTimer(time.Until(expires))
		defer deadline.Stop()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case <-deadline.C:
				return
			case <-ticker.C:
				next, pool, err := t.certificates.Load()
				if err != nil || !cert.Leaf.Equal(next.Leaf) || !roots.Equal(pool) {
					return
				}
			}
		}
	}()
	return resp, nil
}

func (t *managerTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.current.CloseIdleConnections()
}

type managerControlBody struct {
	io.ReadCloser
	stop context.CancelFunc
}

func (b *managerControlBody) Close() error {
	b.stop()
	return b.ReadCloser.Close()
}

// NewManagerConnection validates the component environment and constructs the
// shared mTLS state used by the Manager client and, for Gateway, Agent clients.
func NewManagerConnection() (*ManagerConnection, error) {
	address := strings.TrimSpace(os.Getenv("GITEA_CODESPACE_MANAGER_URL"))
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, errors.New("GITEA_CODESPACE_MANAGER_URL must be a Manager root URL")
	}
	if endpoint.Scheme != "https" {
		return nil, errors.New("manager component API requires HTTPS")
	}
	certificateDirectory := strings.TrimSpace(os.Getenv("GITEA_CODESPACE_CERTIFICATE_DIRECTORY"))
	if certificateDirectory == "" {
		certificateDirectory = "/var/run/codespace/identity"
	}
	managerIdentity := strings.TrimSpace(os.Getenv("GITEA_CODESPACE_MANAGER_IDENTITY"))
	if _, err := identitypkg.ParseManagerURI(managerIdentity); err != nil {
		return nil, fmt.Errorf("GITEA_CODESPACE_MANAGER_IDENTITY: %w", err)
	}
	certificates, err := transport.NewFileCertificates(certificateDirectory)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := certificates.Client(func(identity *url.URL) error {
		if identity.String() != managerIdentity {
			return fmt.Errorf("manager identity does not match this Codespace installation")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	httpTransport := http.DefaultTransport.(*http.Transport).Clone()
	httpTransport.ResponseHeaderTimeout = 30 * time.Second
	httpTransport.ForceAttemptHTTP2 = true
	httpTransport.TLSClientConfig = tlsConfig
	httpClient := &http.Client{
		Transport: &managerTransport{certificates: certificates, current: httpTransport},
		// Component credentials are bound to the configured Manager endpoint.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	baseURL := strings.TrimRight(address, "/")
	service := componentv1connect.NewComponentServiceClient(connect.NewClient(connecthttp.NewTransport(httpClient, baseURL, connecthttp.WithGRPC())))
	return &ManagerConnection{Service: service, Certificates: certificates, httpClient: httpClient}, nil
}

// Close releases idle Manager connections.
func (c *ManagerConnection) Close() {
	if c != nil && c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
}
