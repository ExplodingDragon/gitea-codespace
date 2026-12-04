// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace-proto-go/codespace/v1/codespacev1connect"
	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"gitea.dev/codespace/internal/rpc/agent/v1/agentv1connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAgentResultReplay(t *testing.T) {
	cs := &api.Codespace{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: "codespace-test", UID: "runtime-uid"}, Spec: api.CodespaceSpec{Operation: api.Operation{Type: "create", Version: 1}}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(cs).WithObjects(cs).Build()
	server := &AgentControlServer{Client: c}
	report := &agentv1.AgentReport{
		OperationRversion: 1,
		Result:            &agentv1.OperationResult{Status: codespacev1.FinalStatus_FINAL_STATUS_DONE},
		Boot:              &codespacev1.RuntimeBoot{OperationRversion: 1, Stage: codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_READY, StartedUnix: 1, LastUpdateUnix: 2},
		Target:            &agentv1.AccessTarget{Version: 1, Ready: true, PrimaryContainerId: "container", WorkspaceFolder: "/workspaces/project"},
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	require.NoError(t, server.saveReport(t.Context(), cs, report))
	require.Equal(t, []api.AgentEndpoint{}, cs.Status.Target.Endpoints)
	cs.Status.SettledOperationVersion = 1
	require.NoError(t, c.Status().Update(t.Context(), cs))
	require.NoError(t, server.saveReport(t.Context(), cs, report))
	require.EqualValues(t, 1, cs.Status.SettledOperationVersion)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	report.Target.PrimaryContainerId = "other-container"
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(server.saveReport(t.Context(), cs, report)))
	report.Target.PrimaryContainerId = "container"
	report.Result.Status = codespacev1.FinalStatus_FINAL_STATUS_FAILED
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(server.saveReport(t.Context(), cs, report)))
}

func TestAgentControlRecovery(t *testing.T) {
	site := testSite("example", "site-uid")
	site.Status.NamespaceUID = "namespace-uid"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "codespace-example", UID: "namespace-uid", Labels: map[string]string{SiteUIDLabel: string(site.UID)}}}
	cs := &api.Codespace{
		ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: ns.Name, UID: "runtime-uid"},
		Spec:       api.CodespaceSpec{Site: api.ResourceReference{Name: site.Name, UID: site.UID}, Operation: api.Operation{Type: "stop", Version: 3}},
		Status:     api.CodespaceStatus{Pod: api.ObservedResource{Name: "runtime", UID: "pod-uid"}},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: cs.Status.Pod.Name, Namespace: ns.Name, UID: cs.Status.Pod.UID, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(cs, api.GroupVersion.WithKind("Codespace"))}}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(cs).WithObjects(site, ns, cs, pod).
		WithIndex(&api.GiteaSite{}, IdentityUIDIndex, func(object client.Object) []string { return []string{string(object.GetUID())} }).
		WithIndex(&api.Codespace{}, IdentityUIDIndex, func(object client.Object) []string { return []string{string(object.GetUID())} }).Build()
	server := &AgentControlServer{Client: c, IdentityIndex: c, Connections: newSiteConnectionStore(c, "codespace-system")}
	_, handler := server.Handler()
	identity, err := url.Parse("spiffe://codespace/agent/site-uid/runtime-uid/pod-uid")
	require.NoError(t, err)
	certificate := &x509.Certificate{URIs: []*url.URL{identity}}
	open := func() (<-chan struct{}, *io.PipeWriter) {
		reader, writer := io.Pipe()
		req := httptest.NewRequest(http.MethodPost, agentv1connect.AgentControlServiceControlProcedure, reader)
		req.ProtoMajor, req.ProtoMinor = 2, 0
		req.Header.Set("Content-Type", "application/connect+proto")
		req.Header.Set("Connect-Protocol-Version", "1")
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{certificate}, VerifiedChains: [][]*x509.Certificate{{certificate}}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(httptest.NewRecorder(), req)
		}()
		t.Cleanup(func() { _ = writer.Close() })
		return done, writer
	}
	firstDone, _ := open()
	require.Eventually(t, func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.sessions[cs.UID] != nil
	}, time.Second, time.Millisecond)
	secondDone, writer := open()
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("superseded control stream remained blocked in Receive")
	}
	server.mu.Lock()
	active := len(server.sessions)
	server.mu.Unlock()
	require.Equal(t, 1, active)
	require.NoError(t, writer.Close())
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("closed control stream did not release its session")
	}
	server.mu.Lock()
	active = len(server.sessions)
	server.mu.Unlock()
	require.Zero(t, active)

	// The TLS verifier has separate coverage; this fixture supplies its verified
	// identity to exercise result recovery over a real HTTP/2 control stream.
	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{certificate}, VerifiedChains: [][]*x509.Certificate{{certificate}}}
		handler.ServeHTTP(w, r)
	}))
	httpServer.EnableHTTP2 = true
	httpServer.StartTLS()
	defer httpServer.Close()
	remote := agentv1connect.NewAgentControlServiceClient(connect.NewClient(connecthttp.NewTransport(httpServer.Client(), httpServer.URL, connecthttp.WithGRPC())))
	stream, err := remote.Control(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, stream.Close()) }()
	require.NoError(t, stream.Send(&agentv1.ControlRequest{
		SessionId: "reconnected", Sequence: 1,
		Report: &agentv1.AgentReport{OperationRversion: 3, Result: &agentv1.OperationResult{Status: codespacev1.FinalStatus_FINAL_STATUS_DONE}},
	}))
	response, err := stream.Receive()
	require.NoError(t, err)
	require.Zero(t, response.PermitValidForMilliseconds)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	require.NotNil(t, cs.Status.Result)
	require.True(t, cs.Status.Result.Succeeded)
	cs.Status.SettledOperationVersion = 3
	cs.Status.Result = nil
	require.NoError(t, c.Status().Update(t.Context(), cs))
	server.Authority.Grant(cs.UID, 3, time.Now().Add(time.Minute))
	require.NoError(t, stream.Send(&agentv1.ControlRequest{
		SessionId: "reconnected", Sequence: 2, AcceptedOperationRversion: 3,
		Report: &agentv1.AgentReport{OperationRversion: 3},
	}))
	response, err = stream.Receive()
	require.NoError(t, err)
	require.Zero(t, response.PermitValidForMilliseconds)
	require.Nil(t, response.Operation)
	require.NoError(t, stream.CloseSend())

	access := &runtimeAccessTestServer{t: t}
	giteaMux := http.NewServeMux()
	rpcServer := connect.NewServer()
	codespacev1connect.RegisterManagerServiceHandler(rpcServer, access)
	giteaHandler := http.NewServeMux()
	connecthttp.Mount(giteaHandler, rpcServer)
	path := "/" + codespacev1connect.ManagerServiceName + "/"

	giteaMux.Handle("/api/codespace"+path, http.StripPrefix("/api/codespace", giteaHandler))
	gitea := httptest.NewTLSServer(giteaMux)
	defer gitea.Close()
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(site), site))
	site.Spec.URL = gitea.URL
	site.Spec.CABundle = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gitea.Certificate().Raw}))
	site.Status.CanonicalURL = "https://gitea.example.com"
	// Site status is not registered separately in this fixture.
	require.NoError(t, c.Update(t.Context(), site))
	credential := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: site.Spec.Credential.Name, Namespace: "codespace-system", UID: site.Spec.Credential.UID, Labels: map[string]string{SiteUIDLabel: string(site.UID)}}, Data: map[string][]byte{"managerSecret": []byte("test-manager-secret")}}
	require.NoError(t, c.Create(t.Context(), credential))
	server.ManagementNamespace = credential.Namespace
	cs.Spec.Operation.Type, cs.Spec.Operation.Version = "create", 4
	cs.Spec.CodespaceID = 1
	cs.Spec.Runtime = testRuntime()
	cs.Spec.Runtime.GitSSHKeyType = "rsa-4096"
	cs.Spec.Operation.Payload.Raw, err = protojson.Marshal(&codespacev1.OperationPayload{OperationRversion: 4, CodespaceId: cs.Spec.CodespaceID, Command: &codespacev1.OperationPayload_Create{Create: &codespacev1.CreateOperationPayload{}}})
	require.NoError(t, err)
	require.NoError(t, c.Update(t.Context(), cs))
	// A new leader can receive Agent facts before renewing its execution lease.
	recovering, err := remote.Control(t.Context())
	require.NoError(t, err)
	require.NoError(t, recovering.Send(&agentv1.ControlRequest{SessionId: "recovering", Sequence: 1, AcceptedOperationRversion: 4,
		Report: &agentv1.AgentReport{OperationRversion: 4, Boot: &codespacev1.RuntimeBoot{OperationRversion: 4, Stage: codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_PREPARE_RUNTIME, StartedUnix: 1, LastUpdateUnix: 2}},
	}))
	_, err = recovering.Receive()
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.NoError(t, recovering.Close())
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	require.NotNil(t, cs.Status.Boot)
	require.EqualValues(t, 4, cs.Status.Boot.OperationVersion)
	server.Authority.Grant(cs.UID, 4, time.Now().Add(time.Minute))
	startup, err := remote.Control(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, startup.Close()) }()
	require.NoError(t, startup.Send(&agentv1.ControlRequest{SessionId: "new-pod", Sequence: 1, Report: &agentv1.AgentReport{OperationRversion: 3, Result: &agentv1.OperationResult{Status: codespacev1.FinalStatus_FINAL_STATUS_DONE}}}))
	response, err = startup.Receive()
	require.NoError(t, err)
	require.Equal(t, "rsa-4096", response.Runtime.GitSshKeyType)
	require.Equal(t, "https://gitea.example.com", response.Runtime.GiteaUrl)
	require.Equal(t, site.Spec.CABundle, response.Runtime.GiteaCaBundle)
	require.EqualValues(t, 4, response.Operation.OperationRversion)
	require.Zero(t, response.PermitValidForMilliseconds)
	require.Nil(t, response.Access)
	require.NoError(t, startup.Send(&agentv1.ControlRequest{SessionId: "new-pod", Sequence: 2, AcceptedOperationRversion: 4, Report: &agentv1.AgentReport{OperationRversion: 4, GitSshPublicKey: []byte("public-key")}}))
	response, err = startup.Receive()
	require.NoError(t, err)
	require.EqualValues(t, 4, response.OperationRversion)
	require.Nil(t, response.Operation)
	require.Nil(t, response.Runtime)
	require.Equal(t, "runtime-token", response.Access.GiteaToken)
	require.Positive(t, response.PermitValidForMilliseconds)
	require.NoError(t, startup.CloseSend())
	_, err = remote.UploadLogs(t.Context(), &agentv1.UploadLogsRequest{OperationRversion: 4, Lines: []*codespacev1.LogLine{{TimestampUnixNano: time.Now().UnixNano(), Message: "Agent started"}}})
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	logs, _ := testOperationLogs(t, &operationLogRemote{update: func(ctx context.Context, _ *codespacev1.UpdateLogRequest) (*codespacev1.UpdateLogResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	logs.OpenSite(t.Context(), site.UID)
	t.Cleanup(func() { logs.CloseSite(site.UID) })
	server.Logs = logs
	reply, err := remote.UploadLogs(t.Context(), &agentv1.UploadLogsRequest{OperationRversion: 4, Lines: []*codespacev1.LogLine{{TimestampUnixNano: time.Now().UnixNano(), Message: "Agent started"}}})
	require.NoError(t, err)
	require.False(t, reply.Closed)
	_, err = remote.ReportEvent(t.Context(), &agentv1.ReportEventRequest{Type: "webide.error", Message: "example event"})
	require.NoError(t, err)
	_, err = remote.ReportEvent(t.Context(), &agentv1.ReportEventRequest{Type: "bad type", Message: "example event"})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = remote.UploadLogs(t.Context(), &agentv1.UploadLogsRequest{OperationRversion: 5})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	reply, err = remote.UploadLogs(t.Context(), &agentv1.UploadLogsRequest{OperationRversion: 3})
	require.NoError(t, err)
	require.True(t, reply.Closed)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	cs.Spec.Runtime.Isolation = api.IsolationKata
	require.NoError(t, c.Update(t.Context(), cs))
	cs.Status.Volume = api.ObservedResource{Name: "data", UID: "volume-uid"}
	require.NoError(t, c.Status().Update(t.Context(), cs))
	volume := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: cs.Namespace, UID: cs.Status.Volume.UID, Labels: map[string]string{SiteUIDLabel: string(site.UID), RuntimeUIDLabel: string(cs.UID)}}}
	require.NoError(t, c.Create(t.Context(), volume))
	_, err = remote.PrepareVolume(t.Context(), &agentv1.PrepareVolumeRequest{})
	require.NoError(t, err)
	_, err = remote.PrepareVolume(t.Context(), &agentv1.PrepareVolumeRequest{})
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	require.Equal(t, "started", cs.Status.VolumeInitialization)
	for range 2 {
		_, err = remote.PrepareVolume(t.Context(), &agentv1.PrepareVolumeRequest{Initialized: true})
		require.NoError(t, err)
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	require.Equal(t, "ready", cs.Status.VolumeInitialization)
	cs.Spec.Operation.Type, cs.Spec.Operation.Version = "resume", 5
	require.NoError(t, c.Update(t.Context(), cs))
	server.Authority.Grant(cs.UID, 5, time.Now().Add(time.Minute))
	_, err = remote.PrepareVolume(t.Context(), &agentv1.PrepareVolumeRequest{})
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	_, err = remote.PrepareVolume(t.Context(), &agentv1.PrepareVolumeRequest{Initialized: true})
	require.NoError(t, err)
	server.Authority.Revoke(cs.UID)
	_, err = remote.PrepareVolume(t.Context(), &agentv1.PrepareVolumeRequest{Initialized: true})
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

type runtimeAccessTestServer struct {
	codespacev1connect.UnimplementedManagerServiceHandler
	t *testing.T
}

func (s *runtimeAccessTestServer) RequestRuntimeAccess(ctx context.Context, request *codespacev1.RequestRuntimeAccessRequest) (*codespacev1.RequestRuntimeAccessResponse, error) {
	info, _ := connect.CallInfoForServerContext(ctx)
	require.Equal(s.t, "test-manager-secret", info.RequestHeader().Get("x-codespace-manager-secret"))
	require.Equal(s.t, []byte("public-key"), request.GitSshPublicKey)
	return &codespacev1.RequestRuntimeAccessResponse{Access: &codespacev1.RuntimeAccessBundle{GiteaToken: "runtime-token"}}, nil
}

func TestAgentStartupValidatesReadyTarget(t *testing.T) {
	cs := &api.Codespace{Spec: api.CodespaceSpec{Operation: api.Operation{Type: "resume", Version: 3}}}
	report := &agentv1.AgentReport{
		OperationRversion: 3,
		Result:            &agentv1.OperationResult{Status: codespacev1.FinalStatus_FINAL_STATUS_DONE},
		Boot:              &codespacev1.RuntimeBoot{OperationRversion: 2, Stage: codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_READY, StartedUnix: 1, LastUpdateUnix: 2},
		Target:            &agentv1.AccessTarget{Version: 3, Ready: true, PrimaryContainerId: "container", WorkspaceFolder: "/workspaces/project", Endpoints: []*agentv1.EndpointTarget{{Endpoint: &codespacev1.RuntimeEndpoint{EndpointId: "workspace", Label: "Workspace", Public: true}, ContainerId: "container", Port: 13337}}},
	}
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(applyAgentReport(cs, report)))
	report.Boot.OperationRversion = 3
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(applyAgentReport(cs, report)))
	report.Target.Endpoints = nil
	report.Target.WorkspaceFolder = ""
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(applyAgentReport(cs, report)))
	report.Target.WorkspaceFolder = "/workspaces/project"
	require.NoError(t, applyAgentReport(cs, report))
	require.True(t, cs.Status.Target.Ready)
	require.Empty(t, cs.Status.Target.Endpoints)
}

func TestExecutionAuthorityVersions(t *testing.T) {
	authority := &ExecutionAuthority{}
	require.Zero(t, authority.Remaining("runtime", 1))
	authority.Grant("runtime", 2, time.Now().Add(time.Minute))
	authority.Grant("runtime", 1, time.Now().Add(time.Hour))
	require.Zero(t, authority.Remaining("runtime", 1))
	require.Positive(t, authority.Remaining("runtime", 2))
	authority.Grant("runtime", 3, time.Now().Add(-time.Second))
	require.Zero(t, authority.Remaining("runtime", 2))
	require.Zero(t, authority.Remaining("runtime", 3))
	authority.Grant("runtime", 4, time.Now().Add(time.Minute))
	authority.RevokeVersion("runtime", 3)
	require.Positive(t, authority.Remaining("runtime", 4))
	authority.RevokeVersion("runtime", 4)
	require.Zero(t, authority.Remaining("runtime", 4))
}

func TestAgentProgressAndTargetRefresh(t *testing.T) {
	cs := &api.Codespace{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: "codespace-example", UID: "runtime-uid"}, Spec: api.CodespaceSpec{Operation: api.Operation{Type: "create", Version: 1}}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithStatusSubresource(cs).WithObjects(cs).Build()
	server := &AgentControlServer{Client: c}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(cs), cs))
	report := &agentv1.AgentReport{OperationRversion: 1, Boot: &codespacev1.RuntimeBoot{OperationRversion: 1, Stage: codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_PREPARE_RUNTIME, StartedUnix: 1, LastUpdateUnix: 2}}
	require.NoError(t, server.saveReport(t.Context(), cs, report))
	require.Nil(t, cs.Status.Result)
	version := cs.ResourceVersion
	require.NoError(t, server.saveReport(t.Context(), cs, report))
	require.Equal(t, version, cs.ResourceVersion)
	report.Boot.Stage, report.Boot.LastUpdateUnix = codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_READY, 3
	report.Target = &agentv1.AccessTarget{Version: 1, Ready: true, PrimaryContainerId: "container", WorkspaceFolder: "/workspaces/project", Endpoints: []*agentv1.EndpointTarget{{Endpoint: &codespacev1.RuntimeEndpoint{EndpointId: "workspace", Label: "Workspace"}, ContainerId: "container", Port: 13337}}}
	report.Result = &agentv1.OperationResult{Status: codespacev1.FinalStatus_FINAL_STATUS_DONE}
	require.NoError(t, server.saveReport(t.Context(), cs, report))
	require.Equal(t, "/workspaces/project", cs.Status.Target.WorkspaceFolder)
	report.Result = nil
	report.Target.Version++
	report.Target.Endpoints = append(report.Target.Endpoints, &agentv1.EndpointTarget{Endpoint: &codespacev1.RuntimeEndpoint{EndpointId: "p8000", Label: "Preview", Public: true, Port: 8000}, ContainerId: "container", Port: 8000})
	require.NoError(t, server.saveReport(t.Context(), cs, report))
	require.Len(t, cs.Status.Target.Endpoints, 2)
	report.Target.Version++
	report.Target.Endpoints[1].Endpoint.Port = 9000
	require.Error(t, server.saveReport(t.Context(), cs, report))
	report.Target.Endpoints[1].Endpoint.Port = 8000
	for _, id := range []string{"trailing-", strings.Repeat("x", 31)} {
		report.Target.Endpoints[1].Endpoint.EndpointId = id
		require.Error(t, server.saveReport(t.Context(), cs, report))
	}
	report.Target = &agentv1.AccessTarget{Version: 3}
	require.NoError(t, server.saveReport(t.Context(), cs, report))
	require.False(t, cs.Status.Target.Ready)
	require.True(t, cs.Status.Result.Succeeded)
}
