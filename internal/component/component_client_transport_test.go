// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package component

import (
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	identitypkg "gitea.dev/codespace/internal/identity"
	"gitea.dev/codespace/internal/rpc/component/v1/componentv1connect"
	"gitea.dev/codespace/internal/transport"
	"github.com/stretchr/testify/require"
)

func TestManagerControlReconnectAuthenticatesOnNewConnection(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	authority, err := identitypkg.NewAuthority(now)
	require.NoError(t, err)
	directory := t.TempDir()
	managerIdentity := identitypkg.ManagerURI("test-manager")
	leaf, err := authority.Issue(managerIdentity, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, now)
	require.NoError(t, err)
	for name, data := range map[string][]byte{
		"tls.crt": leaf.Certificate,
		"tls.key": leaf.PrivateKey,
		"ca.crt":  leaf.Root,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(directory, name), data, 0o600))
	}
	certificates, err := transport.NewFileCertificates(directory)
	require.NoError(t, err)
	serverTLS, err := certificates.Server(func(*url.URL) error { return nil })
	require.NoError(t, err)
	addresses := make(chan string, 2)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addresses <- r.RemoteAddr
		w.WriteHeader(http.StatusOK)
	}))
	server.EnableHTTP2 = true
	server.TLS = serverTLS
	server.StartTLS()
	defer server.Close()
	t.Setenv("GITEA_CODESPACE_MANAGER_URL", server.URL)
	t.Setenv("GITEA_CODESPACE_MANAGER_IDENTITY", managerIdentity)
	t.Setenv("GITEA_CODESPACE_CERTIFICATE_DIRECTORY", directory)
	connection, err := NewManagerConnection()
	require.NoError(t, err)
	defer connection.Close()
	for range 2 {
		resp, err := connection.httpClient.Post(server.URL+componentv1connect.ComponentServiceGatewayControlProcedure, "application/grpc", nil)
		require.NoError(t, err)
		require.Equal(t, 2, resp.ProtoMajor)
		require.NoError(t, resp.Body.Close())
	}
	require.NotEqual(t, <-addresses, <-addresses)
}
