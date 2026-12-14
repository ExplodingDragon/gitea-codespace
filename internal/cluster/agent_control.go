// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace-proto-go/codespace/v1/codespacev1connect"
	"gitea.dev/codespace/devcontainer"
	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	"gitea.dev/codespace/internal/logbuffer"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"gitea.dev/codespace/internal/rpc/agent/v1/agentv1connect"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type executionLease struct {
	version  int64
	deadline time.Time
}

// ExecutionAuthority is rebuilt only from current Gitea replies in the leader term.
type ExecutionAuthority struct {
	mu     sync.Mutex
	leases map[types.UID]executionLease
}

func (a *ExecutionAuthority) Grant(uid types.UID, version int64, deadline time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.leases == nil {
		a.leases = make(map[types.UID]executionLease)
	}
	if old := a.leases[uid]; old.version > version {
		return
	}
	a.leases[uid] = executionLease{version: version, deadline: deadline}
}

func (a *ExecutionAuthority) Remaining(uid types.UID, version int64) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	lease := a.leases[uid]
	if lease.version != version || !time.Now().Before(lease.deadline) {
		return 0
	}
	return time.Until(lease.deadline)
}

func (a *ExecutionAuthority) Revoke(uid types.UID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.leases, uid)
}

func (a *ExecutionAuthority) RevokeVersion(uid types.UID, version int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.leases[uid].version == version {
		delete(a.leases, uid)
	}
}

type agentPeerKey struct{}

type agentSession struct {
	cancel context.CancelFunc
}

var endpointIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,28}[a-z0-9])?$`)

type AgentControlServer struct {
	Client              client.Client
	IdentityIndex       client.Reader
	ManagementNamespace string
	Tickets             *AccessTickets
	Caches              *ComponentServer
	Connections         *siteConnectionStore
	Logs                *codespaceLogs
	Diagnostics         *runtimeDiagnostics
	Authority           ExecutionAuthority
	Samples             ResourceSamples
	mu                  sync.Mutex
	sessions            map[types.UID]*agentSession
}

func (s *AgentControlServer) Handler() (string, http.Handler) {
	rpcServer := connect.NewServer()
	agentv1connect.RegisterAgentControlServiceHandler(rpcServer, s)
	handler := http.NewServeMux()
	connecthttp.Mount(handler, rpcServer, connecthttp.WithReadMaxBytes(api.MaxObjectBytes), connecthttp.WithSendMaxBytes(api.MaxObjectBytes))
	path := "/" + agentv1connect.AgentControlServiceName + "/"

	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "Agent client certificate is required", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), agentPeerKey{}, r.TLS.PeerCertificates[0])
		if r.URL.Path == agentv1connect.AgentControlServiceControlProcedure {
			cs, err := s.current(ctx)
			if err != nil {
				http.Error(w, "Agent identity is no longer current", http.StatusForbidden)
				return
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			current := &agentSession{cancel: cancel}
			// Closing the request body also interrupts an idle stream Receive.
			stopClose := context.AfterFunc(ctx, func() { _ = r.Body.Close() })
			s.mu.Lock()
			if s.sessions == nil {
				s.sessions = make(map[types.UID]*agentSession)
			}
			if previous := s.sessions[cs.UID]; previous != nil {
				previous.cancel()
			}
			s.sessions[cs.UID] = current
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				if s.sessions[cs.UID] == current {
					delete(s.sessions, cs.UID)
				}
				s.mu.Unlock()
				cancel()
				stopClose()
			}()
		}
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *AgentControlServer) current(ctx context.Context) (*api.Codespace, error) {
	certificate, _ := ctx.Value(agentPeerKey{}).(*x509.Certificate)
	cs, _, err := ResolveAgent(ctx, s.IdentityIndex, s.Client, certificate)
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, err.Error()).WithCause(err)
	}
	return cs, nil
}

func (s *AgentControlServer) PrepareVolume(ctx context.Context, request *agentv1.PrepareVolumeRequest) (*agentv1.PrepareVolumeResponse, error) {
	certificate, _ := ctx.Value(agentPeerKey{}).(*x509.Certificate)
	cs, pod, err := ResolveAgent(ctx, s.IdentityIndex, s.Client, certificate)
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, err.Error()).WithCause(err)
	}
	var site api.GiteaSite
	if err := s.Client.Get(ctx, types.NamespacedName{Name: cs.Spec.Site.Name}, &site); err != nil {
		return nil, err
	}
	if !site.Spec.Enabled || !site.DeletionTimestamp.IsZero() || !pod.DeletionTimestamp.IsZero() || !cs.DeletionTimestamp.IsZero() || cs.Status.RecoveryAction != "" ||
		(cs.Spec.Operation.Type != "create" && cs.Spec.Operation.Type != "resume") || s.Authority.Remaining(cs.UID, cs.Spec.Operation.Version) <= 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "volume preparation requires current execution permission")
	}
	var volume corev1.PersistentVolumeClaim
	if cs.Spec.Runtime.StorageVolumeMode() != corev1.PersistentVolumeBlock || cs.Status.Volume.UID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "runtime block volume is not bound")
	}
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: cs.Namespace, Name: cs.Status.Volume.Name}, &volume); err != nil {
		return nil, err
	}
	if volume.UID != cs.Status.Volume.UID || !volume.DeletionTimestamp.IsZero() || volume.Labels[RuntimeUIDLabel] != string(cs.UID) || volume.Labels[SiteUIDLabel] != string(site.UID) {
		return nil, connect.NewError(connect.CodePermissionDenied, "runtime volume identity changed")
	}
	operationVersion, operationType, podUID, volumeUID := cs.Spec.Operation.Version, cs.Spec.Operation.Type, cs.Status.Pod.UID, cs.Status.Volume.UID
	err = updateCodespaceStatus(ctx, s.Client, cs, func(current *api.Codespace) error {
		if current.Spec.Operation.Version != operationVersion || current.Spec.Operation.Type != operationType || (operationType != "create" && operationType != "resume") || current.Status.Pod.UID != podUID || current.Status.Volume.UID != volumeUID || current.Status.RecoveryAction != "" || !current.DeletionTimestamp.IsZero() || s.Authority.Remaining(current.UID, operationVersion) <= 0 {
			return errObservedResourceChanged
		}
		if request.Initialized {
			if current.Status.VolumeInitialization != "ready" {
				current.Status.VolumeInitialization = "ready"
			}
			return nil
		}
		if current.Spec.Operation.Type != "create" || current.Status.VolumeInitialization != "" {
			return connect.NewError(connect.CodeFailedPrecondition, "unrecognized data volume requires administrator recovery")
		}
		// Persist before granting permission: a lost reply cannot authorize another format.
		current.Status.VolumeInitialization = "started"
		return nil
	})
	if errors.Is(err, errObservedResourceChanged) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "runtime identity or execution permission changed").WithCause(err)
	}
	if err != nil {
		return nil, err
	}
	return &agentv1.PrepareVolumeResponse{}, nil
}

func (s *AgentControlServer) gitea(ctx context.Context, cs *api.Codespace) (codespacev1connect.ManagerServiceClient, error) {
	site, err := s.site(ctx, cs)
	if err != nil {
		return nil, err
	}
	return s.Connections.ForSite(ctx, site)
}

func (s *AgentControlServer) site(ctx context.Context, cs *api.Codespace) (*api.GiteaSite, error) {
	var site api.GiteaSite
	if err := s.Client.Get(ctx, types.NamespacedName{Name: cs.Spec.Site.Name}, &site); err != nil {
		return nil, err
	}
	if site.UID != cs.Spec.Site.UID || site.Status.CanonicalURL == "" {
		return nil, fmt.Errorf("site identity is not verified")
	}
	return &site, nil
}

func (s *AgentControlServer) Control(ctx context.Context, stream agentv1connect.AgentControlServiceControlServerStream) error {
	if _, err := s.current(ctx); err != nil {
		return err
	}
	var session string
	var sequence uint64
	var accessVersion int64
	for {
		request, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if request.SessionId == "" || len(request.SessionId) > 64 || (session != "" && request.SessionId != session) || request.Sequence <= sequence || request.Report == nil || request.AcceptedOperationRversion < 0 {
			return connect.NewError(connect.CodeInvalidArgument, "invalid Agent control session")
		}
		session, sequence = request.SessionId, request.Sequence
		cs, err := s.current(ctx)
		if err != nil {
			return err
		}
		remaining := s.Authority.Remaining(cs.UID, cs.Spec.Operation.Version)
		response := &agentv1.ControlResponse{SessionId: session, Sequence: sequence, OperationRversion: cs.Spec.Operation.Version, AccessVerificationKey: s.Tickets.PublicKey(), PermitValidForMilliseconds: remaining.Milliseconds()}
		if request.AcceptedOperationRversion > cs.Spec.Operation.Version {
			return connect.NewError(connect.CodeFailedPrecondition, "agent accepted operation history is ahead of Gitea")
		}
		if request.Report.OperationRversion > cs.Spec.Operation.Version {
			return connect.NewError(connect.CodeFailedPrecondition, "agent operation history is ahead of Gitea")
		}
		currentReport := request.Report.OperationRversion == cs.Spec.Operation.Version
		canceled := cs.Spec.Operation.Type == "abort_create" || cs.Spec.Operation.Type == "abort_resume" || cs.Status.RecoveryAction != ""
		// Reporting a completed fact does not grant permission to execute more work.
		if !canceled {
			switch {
			case currentReport:
				if err := s.saveReport(ctx, cs, request.Report); err != nil {
					return err
				}
				s.Samples.Record(cs, request.Report.ResourceUsage)
			case request.Report.OperationRversion == 0 && (request.Report.Result != nil || request.Report.Boot != nil || request.Report.Target != nil):
				return connect.NewError(connect.CodeInvalidArgument, "agent facts require an operation version")
			}
		}
		if cs.Status.SettledOperationVersion >= cs.Spec.Operation.Version || (cs.Status.Result != nil && cs.Status.Result.Version == cs.Spec.Operation.Version) {
			canceled = true
		}
		if canceled {
			response.PermitValidForMilliseconds = 0
			if err := stream.Send(response); err != nil {
				return err
			}
			continue
		}
		if response.PermitValidForMilliseconds <= 0 {
			return connect.NewError(connect.CodeUnavailable, "execution authority is not available")
		}
		operation := &codespacev1.OperationPayload{}
		if err := protojson.Unmarshal(cs.Spec.Operation.Payload.Raw, operation); err != nil {
			return connect.NewError(connect.CodeInternal, "invalid persisted operation")
		}
		if operation.OperationRversion != cs.Spec.Operation.Version || operation.CodespaceId != cs.Spec.CodespaceID {
			return connect.NewError(connect.CodeFailedPrecondition, "persisted operation identity does not match Codespace")
		}
		if request.AcceptedOperationRversion != cs.Spec.Operation.Version {
			site, err := s.site(ctx, cs)
			if err != nil {
				return err
			}
			response.Runtime = &agentv1.RuntimeOptions{GitSshKeyType: cs.Spec.Runtime.GitSSHKeyType, GiteaUrl: strings.TrimRight(site.Status.CanonicalURL, "/"), GiteaCaBundle: site.Spec.CABundle}
			if s.Caches != nil && operation.GetCreate() != nil {
				response.Runtime.Cache, err = s.Caches.runtimeCache(ctx, site, cs, operation.GetCreate())
				if err != nil {
					return connect.Errorf(connect.CodeUnavailable, "prepare Runtime cache access: %v", err).WithCause(err)
				}
			}
			response.Operation = operation
		}
		if (!currentReport || request.Report.Result == nil) && accessVersion != cs.Spec.Operation.Version && (cs.Spec.Operation.Type == "create" || cs.Spec.Operation.Type == "resume") {
			if len(request.Report.GitSshPublicKey) == 0 {
				// The first response supplies key options. Execution starts only after
				// the Agent has durably created its key and obtained runtime access.
				response.PermitValidForMilliseconds = 0
				if err := stream.Send(response); err != nil {
					return err
				}
				continue
			}
			remote, err := s.gitea(ctx, cs)
			if err != nil {
				return err
			}
			access := &codespacev1.RequestRuntimeAccessRequest{CodespaceId: cs.Spec.CodespaceID, OperationRversion: cs.Spec.Operation.Version, GitSshPublicKey: request.Report.GitSshPublicKey}
			reply, err := remote.RequestRuntimeAccess(ctx, access)
			if err != nil {
				return err
			}
			response.Access, accessVersion = reply.Access, cs.Spec.Operation.Version
			if cs.Spec.Runtime.Debug && reply.Access != nil {
				credentials := []string{reply.Access.GiteaToken}
				for _, secret := range reply.Access.Secrets {
					credentials = append(credentials, secret.GetValue())
				}
				s.Diagnostics.credentials(cs, credentials)
			}
		}
		response.PermitValidForMilliseconds = s.Authority.Remaining(cs.UID, cs.Spec.Operation.Version).Milliseconds()
		if response.PermitValidForMilliseconds <= 0 {
			return connect.NewError(connect.CodeUnavailable, "execution authority expired while preparing control reply")
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
}

func (s *AgentControlServer) saveReport(ctx context.Context, cs *api.Codespace, report *agentv1.AgentReport) error {
	err := updateCodespaceStatus(ctx, s.Client, cs, func(current *api.Codespace) error {
		return applyAgentReport(current, report)
	})
	if errors.Is(err, errObservedResourceChanged) {
		return connect.NewError(connect.CodeFailedPrecondition, "runtime identity changed while applying Agent report").WithCause(err)
	}
	return err
}

func applyAgentReport(cs *api.Codespace, report *agentv1.AgentReport) error {
	if report == nil || report.OperationRversion != cs.Spec.Operation.Version {
		return connect.NewError(connect.CodeFailedPrecondition, "agent report operation changed")
	}
	result := report.Result
	if result != nil && (len(result.Message) > 4096 || (result.Status != codespacev1.FinalStatus_FINAL_STATUS_DONE && result.Status != codespacev1.FinalStatus_FINAL_STATUS_FAILED)) {
		return connect.NewError(connect.CodeInvalidArgument, "invalid Agent operation result")
	}
	startup := cs.Spec.Operation.Type == "create" || cs.Spec.Operation.Type == "resume"
	if result != nil && result.Status == codespacev1.FinalStatus_FINAL_STATUS_DONE && startup {
		if report.Target == nil || !report.Target.Ready || report.Target.Version <= 0 || report.Target.PrimaryContainerId == "" || report.Boot == nil || report.Boot.OperationRversion != cs.Spec.Operation.Version || report.Boot.Stage != codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_READY {
			return connect.NewError(connect.CodeFailedPrecondition, "successful startup requires a ready access target")
		}
	}
	previousBoot := cs.Status.Boot
	previousTarget := cs.Status.Target
	if report.Boot != nil {
		if !startup || report.Boot.OperationRversion != cs.Spec.Operation.Version || report.Boot.Stage < codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_PREPARE_RUNTIME || report.Boot.Stage > codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_READY || report.Boot.StartedUnix <= 0 || report.Boot.LastUpdateUnix < report.Boot.StartedUnix {
			return connect.NewError(connect.CodeInvalidArgument, "invalid Agent boot report")
		}
		if previous, err := runtimeBootToProto(cs.Status.Boot); err != nil {
			return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		} else if previous != nil && previous.OperationRversion == report.Boot.OperationRversion && (previous.Stage > report.Boot.Stage || previous.LastUpdateUnix > report.Boot.LastUpdateUnix || previous.StartedUnix != report.Boot.StartedUnix) {
			return connect.NewError(connect.CodeFailedPrecondition, "agent boot progress regressed")
		}
		boot, err := runtimeBootFromProto(report.Boot)
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
		}
		cs.Status.Boot = boot
	}
	if report.Target != nil {
		if !startup || report.Target.Version <= 0 || (report.Target.Ready && (report.Target.PrimaryContainerId == "" || !devcontainer.IsValidWorkspaceFolder(report.Target.WorkspaceFolder))) {
			return connect.NewError(connect.CodeInvalidArgument, "invalid Agent access target")
		}
		if len(report.Target.Endpoints) > 64 {
			return connect.NewError(connect.CodeInvalidArgument, "too many endpoints")
		}
		target := &api.AgentTarget{
			Version:            report.Target.Version,
			Ready:              report.Target.Ready,
			PrimaryContainerID: report.Target.PrimaryContainerId,
			WorkspaceFolder:    report.Target.WorkspaceFolder,
			// The CRD requires an array even when only SSH access is available.
			Endpoints: make([]api.AgentEndpoint, 0, len(report.Target.Endpoints)),
		}
		seen := make(map[string]bool)
		for _, endpoint := range report.Target.Endpoints {
			if endpoint == nil || endpoint.Endpoint == nil || !endpointIDPattern.MatchString(endpoint.Endpoint.EndpointId) || endpoint.ContainerId == "" || endpoint.Port == 0 || endpoint.Port > 65535 || seen[endpoint.Endpoint.EndpointId] {
				return connect.NewError(connect.CodeInvalidArgument, "invalid endpoint target")
			}
			if endpoint.Endpoint.EndpointId == runtimeendpoint.WorkspaceEndpointID {
				if endpoint.Endpoint.Public || endpoint.Endpoint.Port != 0 || endpoint.ContainerId != target.PrimaryContainerID {
					return connect.NewError(connect.CodeInvalidArgument, "workspace must be private, omit its display port, and belong to the primary container")
				}
			} else if endpoint.Endpoint.Port != endpoint.Port {
				return connect.NewError(connect.CodeInvalidArgument, "endpoint display port does not match its target")
			}
			if err := runtimeendpoint.ValidateLabel(endpoint.Endpoint.Label); err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
			}
			seen[endpoint.Endpoint.EndpointId] = true
			target.Endpoints = append(target.Endpoints, api.AgentEndpoint{ID: endpoint.Endpoint.EndpointId, Label: endpoint.Endpoint.Label, Public: endpoint.Endpoint.Public, ContainerID: endpoint.ContainerId, Port: int32(endpoint.Port)})
		}
		if previous := cs.Status.Target; previous != nil && (target.Version < previous.Version || (target.Version == previous.Version && !reflect.DeepEqual(target, previous))) {
			return connect.NewError(connect.CodeFailedPrecondition, "access target version does not identify the reported content")
		}
		cs.Status.Target = target
	}
	if !reflect.DeepEqual(previousBoot, cs.Status.Boot) || !reflect.DeepEqual(previousTarget, cs.Status.Target) {
		if cs.Status.MetadataGeneration == int64(^uint64(0)>>1) {
			return connect.NewError(connect.CodeResourceExhausted, "runtime metadata generation exhausted")
		}
		cs.Status.MetadataGeneration++
	}
	if result != nil {
		stored := &api.OperationResult{Version: report.OperationRversion, Succeeded: result.Status == codespacev1.FinalStatus_FINAL_STATUS_DONE, Message: result.Message}
		if previous := cs.Status.Result; previous != nil && previous.Version == stored.Version {
			if *previous != *stored {
				return connect.NewError(connect.CodeFailedPrecondition, "operation result was already recorded with different content")
			}
		}
		cs.Status.Result = stored
	}
	if err := api.ValidateObjectSize(cs); err != nil {
		return connect.NewError(connect.CodeResourceExhausted, err.Error()).WithCause(err)
	}
	return nil
}

func (s *AgentControlServer) UploadLogs(ctx context.Context, request *agentv1.UploadLogsRequest) (*agentv1.UploadLogsResponse, error) {
	cs, err := s.current(ctx)
	if err != nil {
		return nil, err
	}
	if request.OperationRversion <= 0 || request.OperationRversion > cs.Spec.Operation.Version {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid Agent log operation")
	}
	if request.OperationRversion < cs.Spec.Operation.Version {
		return &agentv1.UploadLogsResponse{Closed: true}, nil
	}
	if len(request.Lines) == 0 || len(request.Lines) > logbuffer.MaxBatchLines {
		return nil, connect.NewError(connect.CodeInvalidArgument, "invalid Agent log batch size")
	}
	size := 0
	for _, line := range request.Lines {
		if line == nil || line.TimestampUnixNano <= 0 || len(line.Message) > logbuffer.MaxLineBytes || !utf8.ValidString(line.Message) || strings.ContainsAny(line.Message, "\r\n") {
			return nil, connect.NewError(connect.CodeInvalidArgument, "invalid Agent log line")
		}
		size += len(line.Message) + logbuffer.LineOverheadBytes
	}
	if size > logbuffer.MaxBatchBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Agent log batch is too large")
	}
	err = s.Logs.Append(cs, "", request.Lines)
	if errors.Is(err, errCodespaceLogClosed) {
		return &agentv1.UploadLogsResponse{Closed: true}, nil
	}
	if err != nil {
		return nil, err
	}
	return &agentv1.UploadLogsResponse{}, nil
}

func (s *AgentControlServer) ReportEvent(ctx context.Context, request *agentv1.ReportEventRequest) (*agentv1.ReportEventResponse, error) {
	cs, err := s.current(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.Logs.ReportEvent(cs, request.Type, request.Message); err != nil {
		return nil, err
	}
	return &agentv1.ReportEventResponse{}, nil
}
