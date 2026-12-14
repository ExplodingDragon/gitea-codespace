// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace-proto-go/codespace/v1/codespacev1connect"
	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	"gitea.dev/codespace/internal/devcontainerruntime"
	"gitea.dev/codespace/internal/runtimeplatform"
	"gitea.dev/codespace/internal/webide"
	"github.com/gorilla/websocket"
	"github.com/pkg/sftp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/registry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type e2eWebIDEImageResolver struct {
	store *oci.Store
}

func (r e2eWebIDEImageResolver) Resolve(ctx context.Context, image string) (resolvedWebIDEImage, error) {
	named, err := webide.ParseImageReference(image)
	if err != nil {
		return resolvedWebIDEImage{}, err
	}
	reference, err := registry.ParseReference(named.String())
	if err != nil {
		return resolvedWebIDEImage{}, err
	}
	layoutReference := reference.Reference
	if _, err := r.store.Resolve(ctx, layoutReference); err != nil {
		layoutReference = image
	}
	return resolveWebIDEImage(ctx, r.store, named.String(), layoutReference)
}

type e2eWebIDEState struct {
	PrepareCount    int `json:"prepareCount"`
	InitializeCount int `json:"initializeCount"`
	ServeCount      int `json:"serveCount"`
	LastRequest     struct {
		Initialize        bool           `json:"initialize"`
		TemplateOptions   map[string]any `json:"templateOptions"`
		RepositoryOptions map[string]any `json:"repositoryOptions"`
	} `json:"lastRequest"`
}

type lifecycleRemote struct {
	codespacev1connect.UnimplementedManagerServiceHandler

	mu              sync.Mutex
	baseURL         string
	environmentName string
	operation       *codespacev1.OperationPayload
	delivered       bool
	lastFinalized   int64
	logOffsets      map[int64]int64
	logs            map[int64][]string
	metadata        *codespacev1.RuntimeMetadata
	runtimeSettings struct {
		idleTimeoutSeconds    int64
		interactionGeneration int64
	}
	interactionGeneration int64
	finalized             chan *codespacev1.FinalizeOperationRequest
	managerOnline         chan struct{}
	onlineObserved        bool
	sshPublicKey          []byte
}

func newLifecycleRemote() *lifecycleRemote {
	return &lifecycleRemote{
		logOffsets:    make(map[int64]int64),
		logs:          make(map[int64][]string),
		finalized:     make(chan *codespacev1.FinalizeOperationRequest, 8),
		managerOnline: make(chan struct{}),
	}
}

func (s *lifecycleRemote) setOperation(operation *codespacev1.OperationPayload) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.operation = operation
	s.delivered = false
	if create := operation.GetCreate(); create != nil && create.RuntimeSettings != nil {
		s.runtimeSettings.idleTimeoutSeconds = create.RuntimeSettings.IdleTimeoutSeconds
		s.runtimeSettings.interactionGeneration = create.RuntimeSettings.InteractionGeneration
		s.interactionGeneration = create.RuntimeSettings.InteractionGeneration
	}
	if resume := operation.GetResume(); resume != nil && resume.RuntimeSettings != nil {
		s.runtimeSettings.idleTimeoutSeconds = resume.RuntimeSettings.IdleTimeoutSeconds
		s.runtimeSettings.interactionGeneration = resume.RuntimeSettings.InteractionGeneration
		s.interactionGeneration = resume.RuntimeSettings.InteractionGeneration
	}
}

func (s *lifecycleRemote) setRuntimeSettings(settings *codespacev1.EffectiveCodespaceRuntimeSettings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtimeSettings.idleTimeoutSeconds = settings.IdleTimeoutSeconds
	s.runtimeSettings.interactionGeneration = settings.InteractionGeneration
	s.interactionGeneration = settings.InteractionGeneration
}

func (s *lifecycleRemote) CheckManager(_ context.Context, request *codespacev1.CheckManagerRequest) (*codespacev1.CheckManagerResponse, error) {
	return &codespacev1.CheckManagerResponse{GiteaWebUrl: s.baseURL}, nil
}

func (s *lifecycleRemote) RegisterManager(_ context.Context, request *codespacev1.RegisterManagerRequest) (*codespacev1.RegisterManagerResponse, error) {
	if request.Token != strings.Repeat("r", 40) || request.Name == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, "invalid registration")
	}
	return &codespacev1.RegisterManagerResponse{
		ManagerId: 1, ManagerSecret: strings.Repeat("e2e-site-secret-", 3), ManagerName: request.Name, GiteaWebUrl: s.baseURL,
	}, nil
}

func (s *lifecycleRemote) DeclareManager(_ context.Context, request *codespacev1.DeclareManagerRequest) (*codespacev1.DeclareManagerResponse, error) {
	if len(request.Environments) != 1 || request.Environments[0].Tag != s.environmentName {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid declaration")
	}
	s.mu.Lock()
	if request.ManagerRuntimeState == codespacev1.ManagerRuntimeState_MANAGER_RUNTIME_STATE_ONLINE && !s.onlineObserved {
		s.onlineObserved = true
		close(s.managerOnline)
	}
	s.mu.Unlock()
	return &codespacev1.DeclareManagerResponse{
		HeartbeatIntervalMilliseconds:              1000,
		RuntimeMetadataRefreshIntervalMilliseconds: 1000,
		GiteaWebUrl: s.baseURL,
	}, nil
}

func (s *lifecycleRemote) FetchOperations(_ context.Context, request *codespacev1.FetchOperationsRequest) (*codespacev1.FetchOperationsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	response := &codespacev1.FetchOperationsResponse{}
	for _, observed := range request.ObservedOperations {
		if s.operation != nil && observed.CodespaceId == s.operation.CodespaceId && observed.OperationRversion == s.operation.OperationRversion {
			response.RenewedLeases = append(response.RenewedLeases, &codespacev1.RenewedOperationLease{
				CodespaceId: observed.CodespaceId, OperationRversion: observed.OperationRversion, LeaseValidForMilliseconds: 60000,
			})
		}
	}
	if s.operation == nil || s.delivered {
		return response, nil
	}
	startup := s.operation.GetCreate() != nil || s.operation.GetResume() != nil
	if startup && request.StartupCapacityAvailable <= 0 || !startup && request.CleanupCapacityAvailable <= 0 {
		return response, nil
	}
	if create := s.operation.GetCreate(); create != nil {
		accepted := false
		for _, tag := range request.AcceptedCreateTags {
			accepted = accepted || tag == create.EnvironmentTag
		}
		if !accepted {
			return response, nil
		}
	}
	response.Operations = []*codespacev1.OperationPayload{s.operation}
	s.delivered = true
	return response, nil
}

func (s *lifecycleRemote) FinalizeOperation(_ context.Context, request *codespacev1.FinalizeOperationRequest) (*codespacev1.FinalizeOperationResponse, error) {
	s.mu.Lock()
	if s.operation == nil || request.CodespaceId != int64(1) || request.OperationRversion != s.operation.OperationRversion || request.OperationRversion <= s.lastFinalized {
		s.mu.Unlock()
		return nil, connect.NewError(connect.CodeFailedPrecondition, "operation identity changed")
	}
	s.lastFinalized = request.OperationRversion
	s.operation = nil
	s.delivered = false
	s.mu.Unlock()
	s.finalized <- request
	return &codespacev1.FinalizeOperationResponse{}, nil
}

func (s *lifecycleRemote) UpdateLog(_ context.Context, request *codespacev1.UpdateLogRequest) (*codespacev1.UpdateLogResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.CodespaceId != int64(1) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "log identity changed")
	}
	if len(request.Lines) == 0 {
		return &codespacev1.UpdateLogResponse{NextOffset: s.logOffsets[request.OperationRversion]}, nil
	}
	if request.Offset != s.logOffsets[request.OperationRversion] {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "log offset changed")
	}
	s.logOffsets[request.OperationRversion] += int64(len(request.Lines))
	for _, line := range request.Lines {
		s.logs[request.OperationRversion] = append(s.logs[request.OperationRversion], line.Message)
	}
	return &codespacev1.UpdateLogResponse{NextOffset: s.logOffsets[request.OperationRversion]}, nil
}

func (s *lifecycleRemote) ReportRuntimeMetadata(_ context.Context, request *codespacev1.ReportRuntimeMetadataRequest) (*codespacev1.ReportRuntimeMetadataResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.CodespaceId != int64(1) || request.MetadataGeneration <= 0 || request.Metadata == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid runtime metadata")
	}
	s.metadata = request.Metadata
	return &codespacev1.ReportRuntimeMetadataResponse{}, nil
}

func (s *lifecycleRemote) RequestRuntimeAccess(_ context.Context, request *codespacev1.RequestRuntimeAccessRequest) (*codespacev1.RequestRuntimeAccessResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.CodespaceId != int64(1) || request.OperationRversion <= 0 || len(request.GitSshPublicKey) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid runtime access request")
	}
	return &codespacev1.RequestRuntimeAccessResponse{Access: &codespacev1.RuntimeAccessBundle{
		GiteaToken: "e2e-runtime-token", GiteaServerUrl: s.baseURL,
		Secrets:          []*codespacev1.RuntimeSecretEnvironmentVariable{{Name: "E2E_SECRET", Value: "e2e-secret-value"}},
		GitSshKnownHosts: []string{},
	}}, nil
}

func (s *lifecycleRemote) RequestIdleStop(_ context.Context, request *codespacev1.RequestIdleStopRequest) (*codespacev1.RequestIdleStopResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	observed := request.ObservedSettings
	if request.CodespaceId != int64(1) || observed == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid idle stop request")
	}
	if observed.IdleTimeoutSeconds != s.runtimeSettings.idleTimeoutSeconds || observed.InteractionGeneration != s.runtimeSettings.interactionGeneration {
		settings := &codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: s.runtimeSettings.idleTimeoutSeconds, InteractionGeneration: s.runtimeSettings.interactionGeneration}
		return &codespacev1.RequestIdleStopResponse{Outcome: &codespacev1.RequestIdleStopResponse_ObservationChanged{ObservationChanged: &codespacev1.IdleStopObservationChanged{RuntimeSettings: settings}}}, nil
	}
	if s.operation == nil {
		s.operation = &codespacev1.OperationPayload{CodespaceId: 1, OperationRversion: s.lastFinalized + 1, LeaseValidForMilliseconds: 60000, Command: &codespacev1.OperationPayload_Stop{Stop: &codespacev1.StopOperationPayload{}}}
		s.delivered = false
	}
	return &codespacev1.RequestIdleStopResponse{Outcome: &codespacev1.RequestIdleStopResponse_Pending{Pending: &codespacev1.IdleStopPending{}}}, nil
}

func (s *lifecycleRemote) ReportInstances(_ context.Context, request *codespacev1.ReportInstancesRequest) (*codespacev1.ReportInstancesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	response := &codespacev1.ReportInstancesResponse{}
	for _, instance := range request.Instances {
		if instance.CodespaceId != int64(1) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "unknown runtime inventory")
		}
		response.Results = append(response.Results, &codespacev1.RuntimeInstanceResult{
			CodespaceId:              instance.CodespaceId,
			RuntimeSettings:          &codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: s.runtimeSettings.idleTimeoutSeconds, InteractionGeneration: s.runtimeSettings.interactionGeneration},
			CurrentOperationRversion: max(s.lastFinalized, instance.ObservedOperationRversion),
		})
	}
	return response, nil
}

func (s *lifecycleRemote) ValidateOpenToken(_ context.Context, request *codespacev1.ValidateOpenTokenRequest) (*codespacev1.ValidateOpenTokenResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.Code != "lifecycle-e2e" || s.metadata == nil {
		return &codespacev1.ValidateOpenTokenResponse{Outcome: &codespacev1.ValidateOpenTokenResponse_Denied{Denied: &codespacev1.FailureDetail{Category: "invalid_code"}}}, nil
	}
	return &codespacev1.ValidateOpenTokenResponse{Outcome: &codespacev1.ValidateOpenTokenResponse_Allowed{Allowed: &codespacev1.OpenTokenBinding{
		UserId: 1, CodespaceId: int64(1), EndpointId: "workspace", InteractionGeneration: s.interactionGeneration,
	}}}, nil
}

func (s *lifecycleRemote) RevalidateGatewaySession(_ context.Context, request *codespacev1.RevalidateGatewaySessionRequest) (*codespacev1.RevalidateGatewaySessionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	endpoint := request.GetEndpoint()
	sshSession := request.GetSsh()
	endpointAllowed := endpoint != nil && endpoint.UserId == 1 && endpoint.CodespaceId == int64(1) && endpoint.EndpointId == "workspace"
	sshAllowed := sshSession != nil && sshSession.UserId == 1 && sshSession.CodespaceId == int64(1)
	if !endpointAllowed && !sshAllowed {
		return &codespacev1.RevalidateGatewaySessionResponse{Outcome: &codespacev1.RevalidateGatewaySessionResponse_Denied{Denied: &codespacev1.FailureDetail{Category: "invalid_session"}}}, nil
	}
	return &codespacev1.RevalidateGatewaySessionResponse{Outcome: &codespacev1.RevalidateGatewaySessionResponse_Allowed{Allowed: &codespacev1.SessionAllowed{}}}, nil
}

func (s *lifecycleRemote) ValidatePublicEndpoint(_ context.Context, request *codespacev1.ValidatePublicEndpointRequest) (*codespacev1.ValidatePublicEndpointResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.CodespaceId == int64(1) && s.metadata != nil {
		for _, endpoint := range s.metadata.Endpoints {
			if endpoint.EndpointId == request.EndpointId && endpoint.Public {
				return &codespacev1.ValidatePublicEndpointResponse{Outcome: &codespacev1.ValidatePublicEndpointResponse_Allowed{Allowed: &codespacev1.PublicEndpointAllowed{}}}, nil
			}
		}
	}
	return &codespacev1.ValidatePublicEndpointResponse{Outcome: &codespacev1.ValidatePublicEndpointResponse_Denied{Denied: &codespacev1.FailureDetail{Category: "endpoint_unavailable"}}}, nil
}

func (s *lifecycleRemote) VerifySSHPublicKey(_ context.Context, request *codespacev1.VerifySSHPublicKeyRequest) (*codespacev1.VerifySSHPublicKeyResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request.CodespaceId != int64(1) || !bytes.Equal(request.PublicKey, s.sshPublicKey) {
		return &codespacev1.VerifySSHPublicKeyResponse{Outcome: &codespacev1.VerifySSHPublicKeyResponse_Denied{Denied: &codespacev1.FailureDetail{Category: "invalid_key"}}}, nil
	}
	return &codespacev1.VerifySSHPublicKeyResponse{Outcome: &codespacev1.VerifySSHPublicKeyResponse_Allowed{Allowed: &codespacev1.SSHAuthBinding{UserId: 1, InteractionGeneration: s.interactionGeneration}}}, nil
}

func (s *lifecycleRemote) waitFinal(t *testing.T, version int64, timeout time.Duration) {
	t.Helper()
	select {
	case result := <-s.finalized:
		require.Equal(t, version, result.OperationRversion)
		if result.Status != codespacev1.FinalStatus_FINAL_STATUS_DONE {
			s.mu.Lock()
			logs := append([]string(nil), s.logs[version]...)
			s.mu.Unlock()
			if len(logs) > 80 {
				logs = logs[len(logs)-80:]
			}
			t.Fatalf("operation %d finalized as %s; recent lifecycle log:\n%s", version, result.Status, strings.Join(logs, "\n"))
		}
	case <-time.After(timeout):
		s.mu.Lock()
		logs := append([]string(nil), s.logs[version]...)
		s.mu.Unlock()
		if len(logs) > 80 {
			logs = logs[len(logs)-80:]
		}
		t.Fatalf("operation %d was not finalized within %s; recent lifecycle log:\n%s", version, timeout, strings.Join(logs, "\n"))
	}
}

func TestKubernetesE2EProductLifecycle(t *testing.T) {
	testKubernetesProductLifecycle(t, false)
}

func TestKubernetesE2EUSBIPLifecycle(t *testing.T) {
	requireE2E(t)
	if os.Getenv("CODESPACE_E2E_USBIP") != "1" {
		t.Skip("requires the Kata USB/IP guest kernel and virtual device fixture")
	}
	testKubernetesProductLifecycle(t, true)
}

func testKubernetesProductLifecycle(t *testing.T, usbIPE2E bool) {
	t.Helper()
	requireE2E(t)
	runtime := requireE2ERuntime(t)
	listenAddress := requireE2EEnvironment(t, "CODESPACE_E2E_GITEA_LISTEN")
	nodeAddress := requireE2EEnvironment(t, "CODESPACE_E2E_NODE_ADDRESS")
	webIDEImage := requireE2EEnvironment(t, "CODESPACE_E2E_WEB_IDE_IMAGE")
	webIDELayout := requireE2EEnvironment(t, "CODESPACE_E2E_WEB_IDE_LAYOUT")
	kernelRelease := ""
	if usbIPE2E {
		require.Equal(t, api.IsolationKata, runtime.isolation)
		runtime.runtimeClass = requireE2EEnvironment(t, "CODESPACE_E2E_USBIP_RUNTIME_CLASS")
		kernelRelease = requireE2EEnvironment(t, "CODESPACE_E2E_USBIP_KERNEL_RELEASE")
	}
	usbIPE2EDevContainerContent := ""
	if usbIPE2E {
		usbIPE2EDevContainerContent = fmt.Sprintf(`{
				"build":{"dockerfile":"../Dockerfile","context":".."},
				"containerUser":"root","remoteUser":"vscode","overrideCommand":false,"init":false,
				"containerEnv":{"CODESPACE_E2E_USBIP_KERNEL_RELEASE":%q},
				"customizations":{"e2e":{"text":"repository","enabled":false,"count":4,"ratio":3.5,"mode":"safe","items":["repository"],"nested":{"value":"repository-nested"}}}
		}`, kernelRelease)
	}
	require.NotEmpty(t, net.ParseIP(nodeAddress), "CODESPACE_E2E_NODE_ADDRESS must be a Kubernetes node IP")

	listener, err := net.Listen("tcp4", listenAddress)
	require.NoError(t, err)
	host, rawPort, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.ParseInt(rawPort, 10, 32)
	require.NoError(t, err)
	remote := newLifecycleRemote()
	remote.baseURL = "http://" + listener.Addr().String()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	sshSigner, err := ssh.NewSignerFromKey(privateKey)
	require.NoError(t, err)
	remote.sshPublicKey = sshSigner.PublicKey().Marshal()
	repositoryDirectory, commit := lifecycleGitRepository(t, usbIPE2E, usbIPE2EDevContainerContent)
	rpcServer := connect.NewServer()
	codespacev1connect.RegisterManagerServiceHandler(rpcServer, remote)
	handler := http.NewServeMux()
	connecthttp.Mount(handler, rpcServer)
	path := "/" + codespacev1connect.ManagerServiceName + "/"

	mux := http.NewServeMux()
	mux.Handle("/api/codespace"+path, http.StripPrefix("/api/codespace", handler))
	mux.Handle("/repo.git/", http.StripPrefix("/repo.git/", http.FileServer(http.Dir(repositoryDirectory))))
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isRegistration := strings.HasSuffix(r.URL.Path, "/RegisterManager")
		if strings.HasPrefix(r.URL.Path, "/api/codespace/") && !isRegistration && (r.Header.Get("x-codespace-manager-id") != "1" || r.Header.Get("x-codespace-manager-secret") != strings.Repeat("e2e-site-secret-", 3)) {
			http.Error(w, "invalid Manager credential", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 10 * time.Second}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
		if err := <-serveDone; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("stop lifecycle Gitea fixture: %v", err)
		}
	})

	cluster := newE2ECluster(t, 100*time.Minute)
	c, ctx := cluster.Client, cluster.ctx
	managementNamespace := cluster.managementNamespace
	providerStore, err := oci.New(webIDELayout)
	require.NoError(t, err)
	admin := &AdminServer{Client: c, Namespace: managementNamespace, WebIDEResolver: e2eWebIDEImageResolver{store: providerStore}}
	suffix := cluster.runID
	if usbIPE2E {
		suffix += "-usbip"
	}
	templateName, siteName := "e2e-env-"+suffix, "e2e-site-"+suffix
	gatewayName, imageMirrorName, buildCacheName := "e2e-gateway-"+suffix, "e2e-mirror-"+suffix, "e2e-build-"+suffix
	componentNames := []string{gatewayName, imageMirrorName, buildCacheName}
	remote.environmentName = templateName
	namespace := "codespace-" + siteName
	externalGatewayService := "e2e-gateway-nodeport-" + suffix
	t.Cleanup(func() {
		cleanupLifecycleResources(t, c, managementNamespace, siteName, namespace, templateName, externalGatewayService, componentNames)
	})

	runtimeConfiguration := runtime.environmentConfiguration()
	if runtime.isolation == api.IsolationNative {
		runtimeConfiguration.Native.AdditionalGroups = []uint32{29002}
		runtimeConfiguration.Native.DevicePlugins = append(runtimeConfiguration.Native.DevicePlugins,
			runtimeplatform.DevicePluginRequest{
				ResourceName: "e2e.codespace.gitea.dev/nodes", Count: 1,
				CDI: &runtimeplatform.CDIDevicePropagation{Kind: "e2e.codespace.gitea.dev/nodes", Selection: "deviceNodes", DeviceNodePaths: []string{"/dev/e2e-cdi/*"}},
			},
			runtimeplatform.DevicePluginRequest{
				ResourceName: "e2e.codespace.gitea.dev/manual", Count: 1,
				HostAccess: runtimeplatform.HostAccess{
					Devices: []runtimeplatform.DeviceMapping{{Source: "/dev/e2e-plugin", Target: "/dev/e2e-manual", Permissions: "rw"}},
					Mounts: []runtimeplatform.MountMapping{
						{SourceScope: "runtime", Source: "/opt/e2e-plugin/allocation", Target: "/opt/e2e-manual/allocation", ReadOnly: true},
						{SourceScope: "node", Source: "/var/run/codespace-e2e-devices/node.txt", Target: "/opt/e2e-node/proof", ReadOnly: true},
					},
					ForwardEnvironment: []string{"E2E_MANUAL_ID"},
				},
			},
		)
	}
	runtimeConfiguration.DevContainer = devcontainerruntime.Configuration{
		BuildCache: true,
		WebIDE: devcontainerruntime.WebIDEConfiguration{
			Image: webIDEImage,
			Options: apiextensionsv1.JSON{Raw: []byte(`{
				"text":"template","enabled":true,"count":3,"ratio":2.5,"mode":"fast",
				"items":["alpha","beta"],"nested":{"value":"template-nested"}
			}`)},
		},
		Features: []devcontainerruntime.InjectedFeature{{Reference: "ghcr.io/devcontainers/features/common-utils:2"}},
	}
	template := &api.EnvironmentTemplate{ObjectMeta: metav1.ObjectMeta{Name: templateName, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	require.NoError(t, admin.saveEnvironment(ctx, template, adminEnvironmentWrite{adminWriteIdentity: adminWriteIdentity{Name: template.Name}, Spec: api.EnvironmentTemplateSpec{Description: "General development environment", Runtime: runtimeConfiguration}}, true))
	require.Eventually(t, func() bool {
		return c.Get(ctx, client.ObjectKeyFromObject(template), template) == nil && meta.IsStatusConditionTrue(template.Status.Conditions, "Ready")
	}, time.Minute, time.Second)

	gateway := &api.CodespaceComponent{ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	gatewaySpec := testGatewayComponent(gatewayName, "").Spec
	gatewaySpec.DisplayName = "Lifecycle E2E gateway"
	gatewaySpec.Gateway.EndpointBaseURL = "http://" + gatewayName + ".test"
	gatewaySpec.Gateway.SSHExternalAddress = gatewayName + ".test:22"
	require.NoError(t, admin.saveComponent(ctx, gateway, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: gatewayName}, Spec: gatewaySpec}, true))

	imageMirror := &api.CodespaceComponent{ObjectMeta: metav1.ObjectMeta{Name: imageMirrorName, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	imageMirrorSpec := testImageMirrorComponent(imageMirrorName, "").Spec
	imageMirrorSpec.DisplayName, imageMirrorSpec.Cache.MaxSize = "Lifecycle E2E image mirror", "4GiB"
	imageMirrorSpec.Cache.Storage.VolumeSize = "5Gi"
	imageMirrorSpec.Cache.Upstreams = map[string]api.CacheUpstream{
		"docker.io": {Allow: []string{"library/debian*"}},
		"ghcr.io":   {Allow: []string{"devcontainers/features/common-utils*"}},
	}
	require.NoError(t, admin.saveComponent(ctx, imageMirror, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: imageMirrorName}, Spec: imageMirrorSpec}, true))
	buildCache := &api.CodespaceComponent{ObjectMeta: metav1.ObjectMeta{Name: buildCacheName, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	buildCacheSpec := testBuildCacheComponent(buildCacheName, "").Spec
	buildCacheSpec.DisplayName, buildCacheSpec.Cache.MaxSize = "Lifecycle E2E build cache", "4GiB"
	buildCacheSpec.Cache.Storage.VolumeSize = "5Gi"
	require.NoError(t, admin.saveComponent(ctx, buildCache, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: buildCacheName}, Spec: buildCacheSpec}, true))

	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: gatewayName}, gateway))
	nodePortService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: externalGatewayService, Namespace: managementNamespace, Labels: map[string]string{e2eRunLabel: cluster.runID}},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeNodePort,
			Selector: map[string]string{ComponentLabel: "gateway", ComponentUIDLabel: string(gateway.UID)},
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 18081, TargetPort: intstr.FromInt32(8080)},
				{Name: "ssh", Port: 2222, TargetPort: intstr.FromInt32(2222)},
			},
		},
	}
	require.NoError(t, c.Create(ctx, nodePortService))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(nodePortService), nodePortService))
	require.NotZero(t, nodePortService.Spec.Ports[0].NodePort)
	require.NotZero(t, nodePortService.Spec.Ports[1].NodePort)
	gatewaySpec.Gateway.EndpointBaseURL = fmt.Sprintf("http://%s.test:%d", gatewayName, nodePortService.Spec.Ports[0].NodePort)
	gatewaySpec.Gateway.SSHExternalAddress = net.JoinHostPort(gatewayName+".test", strconv.Itoa(int(nodePortService.Spec.Ports[1].NodePort)))
	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, types.NamespacedName{Name: gatewayName}, gateway); err != nil {
			return err
		}
		return admin.saveComponent(ctx, gateway, adminComponentWrite{adminWriteIdentity: adminWriteIdentity{Name: gatewayName}, Spec: gatewaySpec}, false)
	}))

	// The Runtime selects caches by workload readiness and writer permit, not
	// just the Deployment replica count.
	for _, component := range []*api.CodespaceComponent{gateway, imageMirror, buildCache} {
		require.Eventually(t, func() bool {
			if err := c.Get(ctx, client.ObjectKeyFromObject(component), component); err != nil {
				return false
			}
			status, err := admin.componentStatus(ctx, component)
			return err == nil && status.Available && status.ReadyReplicas == status.DesiredReplicas
		}, 3*time.Minute, time.Second, "component %s did not become ready", component.Name)
	}

	quota := corev1.ResourceList{
		corev1.ResourcePods: resource.MustParse("2"), corev1.ResourcePersistentVolumeClaims: resource.MustParse("2"), corev1.ResourceRequestsStorage: resource.MustParse("10Gi"),
		corev1.ResourceRequestsCPU: resource.MustParse("2"), corev1.ResourceRequestsMemory: resource.MustParse("2Gi"),
	}
	siteSpec := adminSiteSpec{
		DisplayName: "Lifecycle E2E site", URL: remote.baseURL, Enabled: true, AcceptCreates: true, StartupConcurrency: 1, CleanupConcurrency: 1,
		Templates:    []api.ResourceReference{{Name: template.Name, UID: template.UID}},
		Gateway:      api.ResourceReference{Name: gateway.Name, UID: gateway.UID},
		ImageMirrors: []api.ResourceReference{{Name: imageMirror.Name, UID: imageMirror.UID}},
		BuildCaches:  []api.ResourceReference{{Name: buildCache.Name, UID: buildCache.UID}},
		Quota:        quota,
		Network: api.SiteNetwork{Egress: api.SiteEgress{AllowInternet: true, Allow: []api.NetworkDestination{
			{CIDR: host + "/32", Protocols: []corev1.Protocol{corev1.ProtocolTCP}, Ports: []api.NetworkPort{{Port: int32(port)}}},
		}}},
	}
	site := &api.GiteaSite{ObjectMeta: metav1.ObjectMeta{Name: siteName, Labels: map[string]string{e2eRunLabel: cluster.runID}}}
	require.NoError(t, admin.saveSite(ctx, site, adminSiteWrite{adminWriteIdentity: adminWriteIdentity{Name: siteName}, Spec: siteSpec, RegistrationToken: strings.Repeat("r", 40)}, true))
	require.Eventually(t, func() bool {
		return c.Get(ctx, client.ObjectKeyFromObject(site), site) == nil && meta.IsStatusConditionTrue(site.Status.Conditions, "InfrastructureReady") && site.Status.CanonicalURL == remote.baseURL
	}, 2*time.Minute, time.Second)
	select {
	case <-remote.managerOnline:
	case <-time.After(2 * time.Minute):
		t.Fatal("site coordinator did not become online")
	}

	devContainerContent := `{
				"image":"docker.io/library/debian:bookworm-slim","remoteUser":"root",
				"customizations":{"e2e":{"text":"repository","enabled":false,"count":4,"ratio":3.5,"mode":"safe","items":["repository"],"nested":{"value":"repository-nested"}}}
			}`
	if usbIPE2E {
		devContainerContent = usbIPE2EDevContainerContent
	} else if runtime.isolation == api.IsolationNative {
		devContainerContent = strings.Replace(devContainerContent, `"remoteUser":"root"`, `"remoteUser":"vscode"`, 1)
	}
	devContainer := &codespacev1.DevContainerConfiguration{Source: &codespacev1.DevContainerConfiguration_TemplateContent{TemplateContent: devContainerContent}}
	if usbIPE2E {
		devContainer.Source = &codespacev1.DevContainerConfiguration_RepositoryPath{RepositoryPath: ".devcontainer/devcontainer.json"}
	}
	remote.setOperation(&codespacev1.OperationPayload{
		CodespaceId: 1, OperationRversion: 1, LeaseValidForMilliseconds: 60000,
		Command: &codespacev1.OperationPayload_Create{Create: &codespacev1.CreateOperationPayload{
			EnvironmentTag:  template.Name,
			Repository:      &codespacev1.RepositoryCheckout{FullName: "tester/repository", CloneUrls: []string{remote.baseURL + "/repo.git"}, StartRef: "refs/heads/main", CommitSha: commit, RepositoryId: 1},
			GitIdentity:     &codespacev1.GitIdentity{GiteaUsername: "tester", GitUserEmail: "tester@example.test", UserId: 1},
			DevContainer:    devContainer,
			RuntimeSettings: &codespacev1.EffectiveCodespaceRuntimeSettings{InteractionGeneration: 1},
		}},
	})
	remote.waitFinal(t, 1, 90*time.Minute)
	remote.mu.Lock()
	createLog := strings.Join(remote.logs[1], "\n")
	remote.mu.Unlock()
	require.Contains(t, createLog, "Dev Container Feature ghcr.io/devcontainers/features/common-utils:2 fetched through mirror")
	require.Contains(t, createLog, "[INFO] [build] Published features image cache")
	require.Contains(t, createLog, "Import and export features build cache (export failures are non-fatal)")

	key := types.NamespacedName{Namespace: namespace, Name: "codespace-1"}
	var codespace api.Codespace
	require.Eventually(t, func() bool {
		return c.Get(ctx, key, &codespace) == nil && codespace.Status.SettledOperationVersion == 1 && codespace.Status.Target != nil && codespace.Status.Target.Ready
	}, time.Minute, time.Second)
	firstPodUID, volumeUID, runtimeAlias := codespace.Status.Pod.UID, codespace.Status.Volume.UID, string(codespace.UID)
	require.NotEmpty(t, firstPodUID)
	require.NotEmpty(t, volumeUID)
	if runtime.isolation == api.IsolationNative {
		var pod corev1.Pod
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: codespace.Status.Pod.Name}, &pod))
		require.Nil(t, pod.Spec.RuntimeClassName)
	}
	require.NoError(t, verifyGatewayWorkspace(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias))
	webIDEClient, err := newGatewayWebIDEClient(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias)
	require.NoError(t, err)
	initialWebIDEState, err := webIDEClient.state(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, initialWebIDEState.PrepareCount)
	require.Equal(t, 1, initialWebIDEState.InitializeCount)
	require.True(t, initialWebIDEState.LastRequest.Initialize)
	require.Equal(t, "template", initialWebIDEState.LastRequest.TemplateOptions["text"])
	require.Equal(t, "repository", initialWebIDEState.LastRequest.RepositoryOptions["text"])
	require.NoError(t, webIDEClient.verifyWebSocket(ctx))
	serveCount := initialWebIDEState.ServeCount
	require.NoError(t, verifyGatewaySSH(ctx, nodeAddress, nodePortService.Spec.Ports[1].NodePort, runtimeAlias, sshSigner, true, runtime.isolation == api.IsolationNative))
	if usbIPE2E {
		require.NoError(t, verifyGatewayUSBIP(t, ctx, nodeAddress, nodePortService.Spec.Ports[1].NodePort, runtimeAlias, privateKey, types.NamespacedName{Namespace: namespace, Name: codespace.Status.Pod.Name}))
		require.Eventually(t, func() bool {
			remote.mu.Lock()
			defer remote.mu.Unlock()
			log := strings.Join(remote.logs[1], "\n")
			return strings.Contains(log, "[EVENT] [usb] USB device ") && strings.Contains(log, "appeared in the Kata guest") && strings.Contains(log, "disconnected from the Kata guest")
		}, 15*time.Second, 100*time.Millisecond, "USB device changes did not reach Gitea logs")
	}
	require.NoError(t, verifyGatewayPublicEndpoint(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias, true))

	remote.setOperation(&codespacev1.OperationPayload{CodespaceId: 1, OperationRversion: 2, LeaseValidForMilliseconds: 60000, Command: &codespacev1.OperationPayload_Stop{Stop: &codespacev1.StopOperationPayload{}}})
	remote.waitFinal(t, 2, 3*time.Minute)
	require.Eventually(t, func() bool {
		return c.Get(ctx, key, &codespace) == nil && codespace.Status.SettledOperationVersion == 2 && meta.IsStatusConditionTrue(codespace.Status.Conditions, "Stopped") && codespace.Status.Pod.UID == ""
	}, time.Minute, time.Second)
	require.Equal(t, volumeUID, codespace.Status.Volume.UID)
	require.NoError(t, verifyGatewayOpenRejected(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias))

	remote.setOperation(&codespacev1.OperationPayload{CodespaceId: 1, OperationRversion: 3, LeaseValidForMilliseconds: 60000, Command: &codespacev1.OperationPayload_Resume{Resume: &codespacev1.ResumeOperationPayload{RuntimeSettings: &codespacev1.EffectiveCodespaceRuntimeSettings{InteractionGeneration: 2}}}})
	remote.waitFinal(t, 3, 8*time.Minute)
	require.Eventually(t, func() bool {
		return c.Get(ctx, key, &codespace) == nil && codespace.Status.SettledOperationVersion == 3 && codespace.Status.Target != nil && codespace.Status.Target.Ready
	}, time.Minute, time.Second)
	require.NotEqual(t, firstPodUID, codespace.Status.Pod.UID)
	require.Equal(t, volumeUID, codespace.Status.Volume.UID)
	require.NoError(t, verifyGatewayWorkspace(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias))
	webIDEClient, err = newGatewayWebIDEClient(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias)
	require.NoError(t, err)
	resumedWebIDEState, err := webIDEClient.state(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, resumedWebIDEState.PrepareCount)
	require.Equal(t, 1, resumedWebIDEState.InitializeCount)
	require.False(t, resumedWebIDEState.LastRequest.Initialize)
	require.Equal(t, serveCount+1, resumedWebIDEState.ServeCount)
	require.NoError(t, verifyGatewayPublicEndpoint(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias, true))
	require.NoError(t, verifyGatewaySSH(ctx, nodeAddress, nodePortService.Spec.Ports[1].NodePort, runtimeAlias, sshSigner, false, runtime.isolation == api.IsolationNative))
	if usbIPE2E {
		require.NoError(t, verifyGatewayUSBIP(t, ctx, nodeAddress, nodePortService.Spec.Ports[1].NodePort, runtimeAlias, privateKey, types.NamespacedName{Namespace: namespace, Name: codespace.Status.Pod.Name}))
	}
	require.NoError(t, verifyGatewayPublicEndpoint(ctx, nodeAddress, nodePortService.Spec.Ports[0].NodePort, gatewayName+".test", runtimeAlias, false))

	remote.setRuntimeSettings(&codespacev1.EffectiveCodespaceRuntimeSettings{IdleTimeoutSeconds: 2, InteractionGeneration: 3})
	remote.waitFinal(t, 4, time.Minute)
	require.Eventually(t, func() bool {
		return c.Get(ctx, key, &codespace) == nil && codespace.Status.SettledOperationVersion == 4 && meta.IsStatusConditionTrue(codespace.Status.Conditions, "Stopped") && codespace.Status.Pod.UID == ""
	}, time.Minute, time.Second)

	remote.setOperation(&codespacev1.OperationPayload{CodespaceId: 1, OperationRversion: 5, LeaseValidForMilliseconds: 60000, Command: &codespacev1.OperationPayload_Delete{Delete: &codespacev1.DeleteOperationPayload{}}})
	remote.waitFinal(t, 5, 3*time.Minute)
	require.Eventually(t, func() bool { return apierrors.IsNotFound(c.Get(ctx, key, &api.Codespace{})) }, 2*time.Minute, time.Second)
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "data-1"}, &corev1.PersistentVolumeClaim{}))
	}, 2*time.Minute, time.Second)
}

func lifecycleGitRepository(t *testing.T, usbIPE2E bool, devContainerContent string) (string, string) {
	t.Helper()
	root := t.TempDir()
	worktree, bare := filepath.Join(root, "worktree"), filepath.Join(root, "repo.git")
	require.NoError(t, os.Mkdir(worktree, 0o755))
	run := func(directory string, arguments ...string) string {
		command := exec.Command("git", append([]string{"-C", directory}, arguments...)...)
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return strings.TrimSpace(string(output))
	}
	run(worktree, "init", "-b", "main")
	run(worktree, "config", "user.name", "Lifecycle E2E")
	run(worktree, "config", "user.email", "e2e@example.test")
	require.NoError(t, os.WriteFile(filepath.Join(worktree, "README.md"), []byte("# Lifecycle E2E\n"), 0o644))
	if usbIPE2E {
		require.NoError(t, os.WriteFile(filepath.Join(worktree, "Dockerfile"), usbIPE2EDevContainerDockerfile, 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(worktree, ".devcontainer"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(worktree, ".devcontainer", "devcontainer.json"), []byte(devContainerContent), 0o644))
	}
	run(worktree, "add", ".")
	run(worktree, "commit", "-m", "initial")
	commit := run(worktree, "rev-parse", "HEAD")
	command := exec.Command("git", "clone", "--bare", worktree, bare)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	run(bare, "update-server-info")
	return bare, commit
}

func verifyGatewayWorkspace(ctx context.Context, node string, port int32, domain, runtimeAlias string) error {
	host := strings.ReplaceAll(runtimeAlias, "-", "") + "." + domain + ":" + strconv.Itoa(int(port))
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	var lastError error
	for range 90 {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s:%d/.gitea-codespace/open?code=lifecycle-e2e", node, port), nil)
		if err != nil {
			return err
		}
		request.Host = host
		response, err := client.Do(request)
		if err == nil && response.StatusCode == http.StatusSeeOther && len(response.Cookies()) != 0 {
			_ = response.Body.Close()
			request, err = http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s:%d/", node, port), nil)
			if err != nil {
				return err
			}
			request.Host = host
			request.AddCookie(response.Cookies()[0])
			response, err = client.Do(request)
			if err == nil {
				body, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
				_ = response.Body.Close()
				if readErr == nil && response.StatusCode >= 200 && response.StatusCode < 500 && response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusNotFound {
					return nil
				}
				lastError = fmt.Errorf("gateway returned %s: %s", response.Status, strings.TrimSpace(string(body)))
			}
		} else {
			if response != nil {
				body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
				_ = response.Body.Close()
				lastError = fmt.Errorf("gateway open returned %s: %s", response.Status, strings.TrimSpace(string(body)))
			} else {
				lastError = err
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(lastError, ctx.Err())
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("gateway workspace did not become available: %w", lastError)
}

type gatewayWebIDEClient struct {
	address string
	host    string
	session *http.Cookie
	client  *http.Client
}

func newGatewayWebIDEClient(ctx context.Context, node string, port int32, domain, runtimeAlias string) (*gatewayWebIDEClient, error) {
	client := &gatewayWebIDEClient{
		address: net.JoinHostPort(node, strconv.Itoa(int(port))),
		host:    strings.ReplaceAll(runtimeAlias, "-", "") + "." + domain + ":" + strconv.Itoa(int(port)),
		client:  &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+client.address+"/.gitea-codespace/open?code=lifecycle-e2e", nil)
	if err != nil {
		return nil, err
	}
	request.Host = client.host
	response, err := client.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusSeeOther || len(response.Cookies()) == 0 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		return nil, fmt.Errorf("open Web IDE session: %s: %s", response.Status, strings.TrimSpace(string(body)))
	}
	client.session = response.Cookies()[0]
	return client, nil
}

func (c *gatewayWebIDEClient) state(ctx context.Context) (e2eWebIDEState, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.address+"/__e2e/state", nil)
	if err != nil {
		return e2eWebIDEState{}, err
	}
	request.Host = c.host
	request.AddCookie(c.session)
	response, err := c.client.Do(request)
	if err != nil {
		return e2eWebIDEState{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return e2eWebIDEState{}, fmt.Errorf("read Web IDE state: %s", response.Status)
	}
	var state e2eWebIDEState
	if err := json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(&state); err != nil {
		return e2eWebIDEState{}, err
	}
	return state, nil
}

func (c *gatewayWebIDEClient) verifyWebSocket(ctx context.Context) error {
	dialer := websocket.Dialer{
		HandshakeTimeout: 20 * time.Second,
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", c.address)
		},
	}
	header := http.Header{
		"Cookie": {(&http.Cookie{Name: c.session.Name, Value: c.session.Value}).String()},
		"Origin": {"http://" + c.host},
	}
	connection, response, err := dialer.DialContext(ctx, "ws://"+c.host+"/__e2e/ws", header)
	if response != nil {
		defer func() { _ = response.Body.Close() }()
	}
	if err != nil {
		return fmt.Errorf("open Web IDE WebSocket: %w", err)
	}
	defer func() { _ = connection.Close() }()
	if err := connection.WriteMessage(websocket.TextMessage, []byte("codespace-e2e")); err != nil {
		return err
	}
	_, message, err := connection.ReadMessage()
	if err != nil {
		return err
	}
	if string(message) != "codespace-e2e" {
		return fmt.Errorf("Web IDE WebSocket returned %q", message)
	}
	return nil
}

func verifyGatewayOpenRejected(ctx context.Context, node string, port int32, domain, runtimeAlias string) error {
	host := strings.ReplaceAll(runtimeAlias, "-", "") + "." + domain + ":" + strconv.Itoa(int(port))
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	var lastResult string
	for range 30 {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s:%d/.gitea-codespace/open?code=lifecycle-e2e", node, port), nil)
		if err != nil {
			return err
		}
		request.Host = host
		response, err := client.Do(request)
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 1024))
			_ = response.Body.Close()
			if readErr != nil {
				return readErr
			}
			lastResult = response.Status + ": " + strings.TrimSpace(string(body))
			if response.StatusCode == http.StatusNotFound {
				if len(response.Cookies()) != 0 {
					return fmt.Errorf("gateway rejected the stopped runtime but issued a session cookie")
				}
				return nil
			}
		} else {
			lastResult = err.Error()
		}
		select {
		case <-ctx.Done():
			return errors.Join(errors.New(lastResult), ctx.Err())
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("gateway did not return 404 after the Runtime stopped; last response was %s", lastResult)
}

func verifyGatewaySSH(ctx context.Context, node string, port int32, runtimeAlias string, signer ssh.Signer, initialize, verifyNativeDevice bool) error {
	address := net.JoinHostPort(node, strconv.Itoa(int(port)))
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("connect Gateway SSH: %w", err)
	}
	defer func() { _ = connection.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = connection.SetDeadline(deadline)
	}
	clientConnection, channels, requests, err := ssh.NewClientConn(connection, address, &ssh.ClientConfig{
		User:            "cs-" + runtimeAlias,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // The E2E uses an ephemeral Gateway host key.
	})
	if err != nil {
		return fmt.Errorf("authenticate Gateway SSH: %w", err)
	}
	client := ssh.NewClient(clientConnection, channels, requests)
	defer func() { _ = client.Close() }()
	reverse, err := client.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("open Dev Container reverse listener: %w", err)
	}
	defer reverse.Close()
	reverseResult := make(chan error, 1)
	go func() {
		connection, err := reverse.Accept()
		if err == nil {
			defer connection.Close()
			_, err = connection.Write([]byte("codespace-reverse-ok"))
		}
		reverseResult <- err
	}()

	run := func(command string) ([]byte, error) {
		if err := connection.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			return nil, err
		}
		session, err := client.NewSession()
		if err != nil {
			return nil, err
		}
		defer func() { _ = session.Close() }()
		return session.CombinedOutput(command)
	}
	probe, err := client.Dial("tcp", reverse.Addr().String())
	if err != nil {
		return fmt.Errorf("connect to reverse listener from Dev Container: %w", err)
	}
	output, readErr := io.ReadAll(probe)
	_ = probe.Close()
	if readErr != nil {
		return fmt.Errorf("Dev Container reverse forwarding returned %q: %w", output, readErr)
	}
	if string(output) != "codespace-reverse-ok" {
		return fmt.Errorf("Dev Container reverse forwarding returned unexpected output %q", output)
	}
	if err := <-reverseResult; err != nil {
		return fmt.Errorf("reverse channel: %w", err)
	}
	if err := reverse.Close(); err != nil {
		return fmt.Errorf("cancel reverse listener: %w", err)
	}
	output, err = run(`sudo -n sh -ec '
test -c /dev/net/tun
trap "ip netns del codespace-e2e-net 2>/dev/null || true" EXIT
ip netns add codespace-e2e-net
ip -n codespace-e2e-net link add test0 type veth peer name test1
ip -n codespace-e2e-net link add br0 type bridge
ip netns exec codespace-e2e-net ip tuntap add tun0 mode tun
ip netns exec codespace-e2e-net ip tuntap add tap0 mode tap
ip -n codespace-e2e-net link show tun0
ip -n codespace-e2e-net link show tap0
'`)
	if err != nil {
		return fmt.Errorf("verify Dev Container network devices: output %q: %w", output, err)
	}
	deviceCheck := ""
	if verifyNativeDevice {
		deviceCheck = `set -e
test "$(id -u)" != 0
test -c /dev/fuse
for allocation in "$CODESPACE_E2E_CDI" "$CODESPACE_E2E_CDI_NODE" "$E2E_MANUAL_ID"; do
  case "$allocation" in fuse0|fuse1) ;; *) printf 'Invalid native allocation: %s\n' "$allocation" >&2; exit 1 ;; esac
done
test -c "/dev/e2e-cdi/$CODESPACE_E2E_CDI_NODE"
test -c /dev/e2e-manual/data
gid=$((29000 + ${CODESPACE_E2E_CDI_NODE#fuse}))
if [ "$(stat -c '%a:%g' "/dev/e2e-cdi/$CODESPACE_E2E_CDI_NODE")" != "660:$gid" ] ||
   [ "$(stat -c '%a:%g' /dev/e2e-manual/data)" != "660:29002" ]; then
  printf 'Expected device mode 660 and groups %s (CDI), 29002 (manual)\n' "$gid" >&2
  stat -c '%n: mode=%a uid=%u gid=%g' "/dev/e2e-cdi/$CODESPACE_E2E_CDI_NODE" /dev/e2e-manual/data >&2
  id >&2
  exit 1
fi
groups=$(id -G)
case " $groups " in *" $gid "*) ;; *) printf 'Missing device group %s; actual groups: %s\n' "$gid" "$groups" >&2; exit 1 ;; esac
printf device-write > "/dev/e2e-cdi/$CODESPACE_E2E_CDI_NODE"
printf device-write > /dev/e2e-manual/data
test "$(cat /opt/e2e-cdi/allocation)" = "$CODESPACE_E2E_CDI_NODE"
test "$(cat /opt/e2e-manual/allocation)" = "$E2E_MANUAL_ID"
test "$(cat /opt/e2e-node/proof)" = node-mount-proof
`
		if initialize {
			deviceCheck += `printf '%s\n' "$CODESPACE_E2E_CDI" "$CODESPACE_E2E_CDI_NODE" "$E2E_MANUAL_ID" "$gid" > .codespace-native-device; `
		} else {
			deviceCheck += `test "$(sed -n '1p' .codespace-native-device)" != "$CODESPACE_E2E_CDI"
test "$(sed -n '2p' .codespace-native-device)" != "$CODESPACE_E2E_CDI_NODE"
test "$(sed -n '3p' .codespace-native-device)" != "$E2E_MANUAL_ID"
previous_gid=$(sed -n '4p' .codespace-native-device)
case " $(id -G) " in *" $previous_gid "*) printf 'Stale device group %s\n' "$previous_gid" >&2; exit 1 ;; esac
`
		}
	}
	if initialize {
		output, err := run(deviceCheck + `test "$E2E_SECRET" = "e2e-secret-value" && test "$(git branch --show-current)" = "main" && test "$0" = "$(getent passwd "$(id -u)" | cut -d: -f7)" && printf lifecycle-persisted > .codespace-lifecycle && printf command-ok`)
		if err != nil {
			return fmt.Errorf("run Gateway SSH command: output %q: %w", output, err)
		}
		if string(output) != "command-ok" {
			return fmt.Errorf("run Gateway SSH command: unexpected output %q", output)
		}
		if err := connection.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			return fmt.Errorf("set Gateway SSH shell deadline: %w", err)
		}
		shell, err := client.NewSession()
		if err != nil {
			return err
		}
		var shellOutput, shellError bytes.Buffer
		shell.Stdin = strings.NewReader("printf '%s' shell-stdin-ok\n")
		shell.Stdout = &shellOutput
		shell.Stderr = &shellError
		err = shell.Shell()
		if err == nil {
			err = shell.Wait()
		}
		_ = shell.Close()
		if err != nil {
			return fmt.Errorf("run Gateway SSH shell: output %q, stderr %q: %w", shellOutput.String(), shellError.String(), err)
		}
		if strings.TrimSpace(shellOutput.String()) != "shell-stdin-ok" {
			return fmt.Errorf("run Gateway SSH shell: unexpected output %q, stderr %q", shellOutput.String(), shellError.String())
		}
		if err := connection.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			return fmt.Errorf("set Gateway SSH PTY deadline: %w", err)
		}
		session, err := client.NewSession()
		if err != nil {
			return err
		}
		if err := session.RequestPty("xterm-256color", 37, 91, ssh.TerminalModes{ssh.ECHO: 0}); err != nil {
			_ = session.Close()
			return fmt.Errorf("request Gateway SSH PTY: %w", err)
		}
		stdin, err := session.StdinPipe()
		if err != nil {
			_ = session.Close()
			return err
		}
		stdout, err := session.StdoutPipe()
		if err != nil {
			_ = session.Close()
			return err
		}
		if err := session.Start(`stty -echo; stty size; while read value; do test "$value" = done && exit; stty size; done`); err != nil {
			_ = session.Close()
			return fmt.Errorf("start Gateway SSH PTY resize check: %w", err)
		}
		reader := bufio.NewReader(stdout)
		initialSize, err := reader.ReadString('\n')
		if err != nil || strings.TrimSpace(initialSize) != "37 91" {
			_ = session.Close()
			return fmt.Errorf("verify Gateway SSH initial PTY size: output %q: %w", initialSize, err)
		}
		if err := session.WindowChange(43, 107); err != nil {
			_ = session.Close()
			return fmt.Errorf("resize Gateway SSH PTY: %w", err)
		}
		var resized string
		for range 20 {
			if _, err := io.WriteString(stdin, "probe\n"); err != nil {
				_ = session.Close()
				return err
			}
			resized, err = reader.ReadString('\n')
			if err != nil || strings.TrimSpace(resized) == "43 107" {
				break
			}
		}
		if err != nil {
			_ = session.Close()
			return fmt.Errorf("verify Gateway SSH resized PTY: output %q: %w", resized, err)
		}
		if strings.TrimSpace(resized) != "43 107" {
			_ = session.Close()
			return fmt.Errorf("verify Gateway SSH resized PTY: unexpected output %q", resized)
		}
		if _, err := io.WriteString(stdin, "done\n"); err != nil {
			_ = session.Close()
			return err
		}
		if err := session.Wait(); err != nil {
			_ = session.Close()
			return fmt.Errorf("finish Gateway SSH PTY resize check: %w", err)
		}
		_ = session.Close()
		if err := connection.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			return fmt.Errorf("set Gateway SFTP deadline: %w", err)
		}
		files, err := sftp.NewClient(client)
		if err != nil {
			return fmt.Errorf("start Gateway SFTP: %w", err)
		}
		file, err := files.Create(".codespace-sftp")
		if err == nil {
			_, err = file.Write([]byte("sftp-persisted"))
			err = errors.Join(err, file.Close())
		}
		err = errors.Join(err, files.Close())
		if err != nil {
			return fmt.Errorf("write through Gateway SFTP: %w", err)
		}
		if err := connection.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			return fmt.Errorf("set Gateway forwarding deadline: %w", err)
		}
		for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
			endpoint, err := client.Dial("tcp", net.JoinHostPort(host, "13337"))
			if err != nil {
				return fmt.Errorf("open Gateway loopback forwarding for %s: %w", host, err)
			}
			_, writeErr := io.WriteString(endpoint, "GET / HTTP/1.0\r\nHost: localhost\r\n\r\n")
			response, readErr := http.ReadResponse(bufio.NewReader(endpoint), nil)
			if readErr == nil {
				_, readErr = io.ReadAll(io.LimitReader(response.Body, 4096))
				readErr = errors.Join(readErr, response.Body.Close())
			}
			closeErr := endpoint.Close()
			if errors.Is(closeErr, io.EOF) {
				closeErr = nil
			}
			if err := errors.Join(writeErr, readErr, closeErr); err != nil || response.ProtoMajor != 1 {
				return fmt.Errorf("verify Gateway loopback forwarding for %s: %w", host, err)
			}
		}
		output, err = run("gitea-codespace-endpoint set 13337 --label Preview --public")
		if err != nil {
			return fmt.Errorf("publish runtime endpoint: output %q: %w", output, err)
		}
		return nil
	}
	output, err = run(deviceCheck + `test "$(cat .codespace-lifecycle)" = "lifecycle-persisted" && test "$(cat .codespace-sftp)" = "sftp-persisted" && printf resumed-ok`)
	if err != nil {
		return fmt.Errorf("verify resumed Gateway SSH workspace: output %q: %w", output, err)
	}
	if string(output) != "resumed-ok" {
		return fmt.Errorf("verify resumed Gateway SSH workspace: unexpected output %q", output)
	}
	output, err = run("gitea-codespace-endpoint delete 13337")
	if err != nil {
		return fmt.Errorf("remove runtime endpoint: output %q: %w", output, err)
	}
	return nil
}

func verifyGatewayPublicEndpoint(ctx context.Context, node string, port int32, domain, runtimeAlias string, available bool) error {
	host := "port-13337-" + strings.ReplaceAll(runtimeAlias, "-", "") + "." + domain + ":" + strconv.Itoa(int(port))
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	var lastStatus string
	for range 30 {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s:%d/", node, port), nil)
		if err != nil {
			return err
		}
		request.Host = host
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			lastStatus = response.Status
			if (available && response.StatusCode >= 200 && response.StatusCode < 400) || (!available && response.StatusCode == http.StatusNotFound) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("gateway public endpoint availability %t was not observed; last response was %s", available, lastStatus)
}

func cleanupLifecycleResources(t *testing.T, c client.Client, managementNamespace, siteName, namespace, templateName, externalService string, componentNames []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var ns corev1.Namespace
	if c.Get(ctx, types.NamespacedName{Name: namespace}, &ns) == nil {
		_ = c.Delete(ctx, &ns, client.Preconditions{UID: &ns.UID})
		for range 60 {
			if apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: namespace}, &ns)) {
				break
			}
			time.Sleep(time.Second)
		}
		if c.Get(ctx, types.NamespacedName{Name: namespace}, &ns) == nil {
			for range 60 {
				var pods corev1.PodList
				if c.List(ctx, &pods, client.InNamespace(namespace)) == nil {
					for i := range pods.Items {
						pods.Items[i].Finalizers = nil
						_ = c.Update(ctx, &pods.Items[i])
					}
				}
				var codespaces api.CodespaceList
				if c.List(ctx, &codespaces, client.InNamespace(namespace)) == nil {
					for i := range codespaces.Items {
						codespaces.Items[i].Finalizers = nil
						_ = c.Update(ctx, &codespaces.Items[i])
					}
				}
				if apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: namespace}, &ns)) {
					break
				}
				time.Sleep(time.Second)
			}
		}
	}
	var site api.GiteaSite
	if c.Get(ctx, types.NamespacedName{Name: siteName}, &site) == nil {
		site.Spec.Enabled = false
		_ = c.Update(ctx, &site)
		site.Finalizers = nil
		_ = c.Update(ctx, &site)
		_ = c.Delete(ctx, &site, client.Preconditions{UID: &site.UID})
	}
	var service corev1.Service
	if c.Get(ctx, types.NamespacedName{Namespace: managementNamespace, Name: externalService}, &service) == nil {
		_ = c.Delete(ctx, &service, client.Preconditions{UID: &service.UID})
	}
	for _, name := range componentNames {
		var component api.CodespaceComponent
		if c.Get(ctx, types.NamespacedName{Name: name}, &component) == nil {
			_ = c.Delete(ctx, &component, client.Preconditions{UID: &component.UID})
		}
		assert.Eventually(t, func() bool {
			return apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: name}, &api.CodespaceComponent{}))
		}, time.Minute, time.Second, "component %s was not finalized", name)
	}
	var template api.EnvironmentTemplate
	if c.Get(ctx, types.NamespacedName{Name: templateName}, &template) == nil {
		_ = c.Delete(ctx, &template, client.Preconditions{UID: &template.UID})
	}
	if err := c.Get(ctx, types.NamespacedName{Name: siteName}, &api.GiteaSite{}); err != nil && !apierrors.IsNotFound(err) {
		t.Logf("verify lifecycle cleanup: %v", err)
	}
}

var _ codespacev1connect.ManagerServiceHandler = (*lifecycleRemote)(nil)
