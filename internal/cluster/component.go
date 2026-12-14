// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	api "gitea.dev/codespace/internal/cluster/api/v1alpha1"
	componentpkg "gitea.dev/codespace/internal/component"
	configpkg "gitea.dev/codespace/internal/config"
	identitypkg "gitea.dev/codespace/internal/identity"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	componentv1 "gitea.dev/codespace/internal/rpc/component/v1"
	"gitea.dev/codespace/internal/rpc/component/v1/componentv1connect"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const RuntimeKeyIndex = "codespace.gitea.dev/runtime-key"

type componentIdentity struct {
	Role, UID string
}

type componentIdentityContextKey struct{}

func componentIdentityHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || len(r.TLS.PeerCertificates[0].URIs) != 1 {
			http.Error(w, "component identity is required", http.StatusUnauthorized)
			return
		}
		certificate := r.TLS.PeerCertificates[0]
		if !time.Now().Before(certificate.NotAfter) {
			http.Error(w, "component identity has expired", http.StatusUnauthorized)
			return
		}
		parsed, err := identitypkg.ParseComponentURI(certificate.URIs[0])
		if err != nil {
			http.Error(w, "component identity is invalid", http.StatusUnauthorized)
			return
		}
		identity := componentIdentity{Role: parsed.Role, UID: parsed.UID}
		ctx, cancel := context.WithDeadline(r.Context(), certificate.NotAfter)
		defer cancel()
		// A stream can still be waiting for its first message at certificate expiry.
		stop := context.AfterFunc(ctx, func() { _ = r.Body.Close() })
		defer stop()
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, componentIdentityContextKey{}, identity)))
	})
}

// ComponentServer projects Kubernetes state and Gitea authorization to
// authenticated component identities. It never exposes Gitea credentials.
type ComponentServer struct {
	componentv1connect.UnimplementedComponentServiceHandler
	Client              client.Client
	IdentityIndex       client.Reader
	ManagementNamespace string
	Tickets             *AccessTickets
	Activity            *RuntimeActivityTracker
	Changes             *ChangeNotifier
	Connections         *siteConnectionStore
}

func (s *ComponentServer) Handler() (string, http.Handler) {
	rpcServer := connect.NewServer()
	componentv1connect.RegisterComponentServiceHandler(rpcServer, s)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpcServer, connecthttp.WithReadMaxBytes(api.MaxObjectBytes), connecthttp.WithSendMaxBytes(api.MaxObjectBytes))
	return "/" + componentv1connect.ComponentServiceName + "/", mux
}

func componentIdentityFromContext(ctx context.Context, roles ...string) (componentIdentity, error) {
	identity, ok := ctx.Value(componentIdentityContextKey{}).(componentIdentity)
	if !ok || !slices.Contains(roles, identity.Role) || identity.UID == "" {
		return componentIdentity{}, connect.Errorf(connect.CodePermissionDenied, "component identity is not authorized for %s", strings.Join(roles, " or "))
	}
	return identity, nil
}

// Use the index for the name and a live read for identity and deletion.
func (s *ComponentServer) currentComponent(ctx context.Context, identity componentIdentity) (*api.CodespaceComponent, error) {
	if s.IdentityIndex == nil {
		return nil, connect.NewError(connect.CodeUnavailable, "component identity index is unavailable")
	}
	var components api.CodespaceComponentList
	if err := s.IdentityIndex.List(ctx, &components, client.MatchingFields{IdentityUIDIndex: identity.UID}); err != nil {
		return nil, err
	}
	if len(components.Items) != 1 {
		return nil, connect.NewError(connect.CodePermissionDenied, "component identity is no longer configured")
	}
	var component api.CodespaceComponent
	if err := s.Client.Get(ctx, client.ObjectKeyFromObject(&components.Items[0]), &component); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, connect.NewError(connect.CodePermissionDenied, "component was removed")
		}
		return nil, err
	}
	if string(component.UID) != identity.UID || component.Spec.Role != identity.Role || !component.DeletionTimestamp.IsZero() {
		return nil, connect.NewError(connect.CodePermissionDenied, "component identity is no longer current")
	}
	return &component, nil
}

func (s *ComponentServer) gatewaySnapshot(ctx context.Context, identity componentIdentity, previous *componentv1.GatewayControlResponse) (*componentv1.GatewayControlResponse, time.Time, error) {
	component, err := s.currentComponent(ctx, identity)
	if err != nil {
		return nil, time.Time{}, err
	}
	config, err := gatewayComponentConfig(component)
	if err != nil {
		return nil, time.Time{}, err
	}
	var sites api.GiteaSiteList
	if err := s.IdentityIndex.List(ctx, &sites, client.MatchingFields{SiteGatewayUIDIndex: identity.UID}); err != nil {
		return nil, time.Time{}, err
	}
	var deadline time.Time
	response := &componentv1.GatewayControlResponse{Config: componentpkg.GatewayConfigToProto(config)}
	for i := range sites.Items {
		site := &sites.Items[i]
		ready := gatewaySiteCondition(site, component.UID)
		grace := identityGraceDeadline(ready)
		if ready == nil || (ready.Status != metav1.ConditionTrue && (previous == nil || !time.Now().Before(grace))) {
			continue
		}
		var runtimes api.CodespaceList
		if err := s.IdentityIndex.List(ctx, &runtimes,
			client.InNamespace("codespace-"+site.Name),
			client.MatchingFields{RuntimeSiteUIDIndex: string(site.UID)},
		); err != nil {
			return nil, time.Time{}, err
		}
		for index := range runtimes.Items {
			route, err := runtimeRoute(ctx, s.IdentityIndex, &runtimes.Items[index], site)
			if err != nil {
				return nil, time.Time{}, err
			}
			if route == nil {
				continue
			}
			if !grace.IsZero() {
				// Only retain previously authorized, unchanged targets. Still honor stops and Pod replacements.
				pos, found := slices.BinarySearchFunc(previous.Runtimes, route, compareRuntimeRoute)
				if !found || !proto.Equal(previous.Runtimes[pos], route) {
					continue
				}
				if deadline.IsZero() || grace.Before(deadline) {
					deadline = grace
				}
			}
			response.Runtimes = append(response.Runtimes, route)
		}
	}
	slices.SortFunc(response.Runtimes, compareRuntimeRoute)
	return response, deadline, nil
}

func compareRuntimeRoute(a, b *componentv1.GatewayRuntimeRoute) int {
	return strings.Compare(a.RuntimeKey, b.RuntimeKey)
}

func gatewaySiteCondition(site *api.GiteaSite, gatewayUID types.UID) *metav1.Condition {
	if !site.Spec.Enabled || site.Spec.Gateway.UID != gatewayUID || site.Status.CanonicalURL == "" || !site.DeletionTimestamp.IsZero() {
		return nil
	}
	ready := meta.FindStatusCondition(site.Status.Conditions, "InfrastructureReady")
	if ready == nil || ready.ObservedGeneration != site.Generation {
		return nil
	}
	return ready
}

func runtimeRoute(ctx context.Context, reader client.Reader, cs *api.Codespace, site *api.GiteaSite) (*componentv1.GatewayRuntimeRoute, error) {
	if !cs.DeletionTimestamp.IsZero() || cs.Status.RecoveryAction != "" || cs.Status.Target == nil || !cs.Status.Target.Ready || cs.Status.Pod.UID == "" {
		return nil, nil
	}
	switch cs.Spec.Operation.Type {
	case "stop", "delete", "abort_create", "abort_resume":
		return nil, nil
	}
	if result := cs.Status.Result; result != nil && result.Version == cs.Spec.Operation.Version && !result.Succeeded {
		return nil, nil
	}
	if site == nil || site.Name != cs.Spec.Site.Name || site.UID != cs.Spec.Site.UID {
		log.FromContext(ctx).Error(fmt.Errorf("runtime site identity changed"), "Reject runtime access target", "codespace", client.ObjectKeyFromObject(cs))
		return nil, nil
	}
	var pod corev1.Pod
	if err := reader.Get(ctx, types.NamespacedName{Namespace: cs.Namespace, Name: cs.Status.Pod.Name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if pod.UID != cs.Status.Pod.UID || !metav1.IsControlledBy(&pod, cs) {
		log.FromContext(ctx).Error(fmt.Errorf("runtime Pod identity changed"), "Reject runtime access target", "codespace", client.ObjectKeyFromObject(cs), "pod", pod.Name)
		return nil, nil
	}
	if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return nil, nil
	}
	var address string
	for _, item := range pod.Status.PodIPs {
		if ip := net.ParseIP(item.IP); ip != nil {
			address = net.JoinHostPort(item.IP, "8444")
			break
		}
	}
	if address == "" && net.ParseIP(pod.Status.PodIP) != nil {
		address = net.JoinHostPort(pod.Status.PodIP, "8444")
	}
	if address == "" {
		return nil, nil
	}
	route := &componentv1.GatewayRuntimeRoute{SiteUid: string(cs.Spec.Site.UID), ResourceUid: string(cs.UID), RuntimeKey: cs.RuntimeKey(), PodUid: string(pod.UID), AgentAddress: address, TargetVersion: cs.Status.Target.Version, GiteaWebUrl: site.Status.CanonicalURL}
	for _, endpoint := range cs.Status.Target.Endpoints {
		route.Endpoints = append(route.Endpoints, &componentv1.GatewayEndpoint{EndpointId: endpoint.ID, Label: endpoint.Label, Public: endpoint.Public})
	}
	slices.SortFunc(route.Endpoints, func(a, b *componentv1.GatewayEndpoint) int { return strings.Compare(a.EndpointId, b.EndpointId) })
	return route, nil
}

// Keep receiving while the Manager also watches for configuration changes.
func receiveControlRequests[T any](ctx context.Context, receive func() (*T, error)) (<-chan *T, <-chan error) {
	requests := make(chan *T)
	receiveErrors := make(chan error, 1)
	go func() {
		for {
			request, err := receive()
			if err != nil {
				receiveErrors <- err
				return
			}
			select {
			case requests <- request:
			case <-ctx.Done():
				return
			}
		}
	}()
	return requests, receiveErrors
}

func (s *ComponentServer) GatewayControl(ctx context.Context, stream componentv1connect.ComponentServiceGatewayControlServerStream) error {
	identity, err := componentIdentityFromContext(ctx, configpkg.RoleGateway)
	if err != nil {
		return err
	}
	// Subscribe before the first snapshot so a concurrent route change is queued.
	changes, unsubscribe := s.Changes.Subscribe(types.UID(identity.UID))
	defer unsubscribe()
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	if strings.TrimSpace(first.SessionId) == "" || first.Sequence == 0 {
		return connect.NewError(connect.CodeInvalidArgument, "gateway control identity is invalid")
	}
	owner := &gatewayActivityReport{
		key:           gatewayActivityKey{componentUID: identity.UID, instance: first.SessionId},
		firstSequence: first.Sequence,
	}
	defer s.Activity.releaseGateway(owner)
	var snapshot *componentv1.GatewayControlResponse
	var graceChanges <-chan time.Time
	authorizedSites := make(map[string]string)
	refreshRoutes := func() (bool, error) {
		updated, deadline, err := s.gatewaySnapshot(ctx, identity, snapshot)
		if err != nil {
			return false, gatewayControlSnapshotError(err)
		}
		graceChanges = nil
		if !deadline.IsZero() {
			graceChanges = time.After(time.Until(deadline))
		}
		if proto.Equal(snapshot, updated) {
			return false, nil
		}
		snapshot = updated
		clear(authorizedSites)
		for _, route := range snapshot.Runtimes {
			authorizedSites[route.RuntimeKey] = route.SiteUid
		}
		return true, nil
	}
	if _, err := refreshRoutes(); err != nil {
		return err
	}
	var sequence uint64
	acknowledge := func(request *componentv1.GatewayControlRequest) error {
		if request.SessionId != owner.key.instance || request.Sequence <= sequence {
			return connect.NewError(connect.CodeInvalidArgument, "gateway control sequence is invalid")
		}
		activity, err := gatewayActivityForRoutes(request, authorizedSites)
		if err != nil {
			return err
		}
		activity.idleTimeout = time.Duration(snapshot.Config.SessionIdleTimeoutMilliseconds) * time.Millisecond
		if err := s.Activity.replaceGateway(owner, activity, time.Now()); err != nil {
			return err
		}
		response := &componentv1.GatewayControlResponse{Sequence: request.Sequence, PermitValidForMilliseconds: gatewayPermitTTL.Milliseconds()}
		if sequence == 0 {
			response.Config, response.Runtimes = snapshot.Config, snapshot.Runtimes
		}
		sequence = request.Sequence
		return stream.Send(response)
	}
	if err := acknowledge(first); err != nil {
		return err
	}
	requests, receiveErrors := receiveControlRequests(ctx, stream.Receive)
	for {
		select {
		case <-ctx.Done():
			return connect.NewError(connect.CodeCanceled, ctx.Err().Error()).WithCause(ctx.Err())
		case err := <-receiveErrors:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case request := <-requests:
			if err := acknowledge(request); err != nil {
				return err
			}
			continue
		case <-changes:
		case <-graceChanges:
		}
		changed, err := refreshRoutes()
		if err != nil {
			return err
		}
		if changed {
			if err := stream.Send(&componentv1.GatewayControlResponse{Sequence: sequence, Config: snapshot.Config, Runtimes: snapshot.Runtimes}); err != nil {
				return err
			}
		}
	}
}

func gatewayControlSnapshotError(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied, connect.CodeNotFound, connect.CodeInvalidArgument, connect.CodeFailedPrecondition:
		return err
	default:
		return connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
	}
}

// A report can race a route change. Ignore entries for old routes, but validate
// both collections before publishing either view of the current activity.
func gatewayActivityForRoutes(request *componentv1.GatewayControlRequest, authorizedSites map[string]string) (gatewayActivity, error) {
	activity := gatewayActivity{
		counts:   make(map[string]int64, len(request.ActiveSessions)),
		sessions: make(map[string]*componentv1.WorkspaceSessionActivity, len(request.WorkspaceSessions)),
	}
	for key, count := range request.ActiveSessions {
		if count < 0 {
			return gatewayActivity{}, connect.NewError(connect.CodeInvalidArgument, "gateway activity count is invalid")
		}
		if _, ok := authorizedSites[key]; ok {
			activity.counts[key] = count
		}
	}
	for _, entry := range request.WorkspaceSessions {
		identity := entry.GetIdentity()
		if site, ok := authorizedSites[identity.GetRuntimeKey()]; !ok || site != identity.GetSiteUid() {
			continue
		}
		if !validWorkspaceIdentity(identity) || entry.LastActiveUnixMilliseconds <= 0 {
			return gatewayActivity{}, connect.NewError(connect.CodeInvalidArgument, "workspace session activity is incomplete")
		}
		if _, duplicate := activity.sessions[identity.SessionId]; duplicate {
			return gatewayActivity{}, connect.NewError(connect.CodeInvalidArgument, "workspace session activity is duplicated")
		}
		activity.sessions[identity.SessionId] = entry
	}
	return activity, nil
}

func gatewayReadError(err error) error {
	if apierrors.IsNotFound(err) {
		return connect.NewError(connect.CodeNotFound, "runtime is not available").WithCause(err)
	}
	return connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
}

func (s *ComponentServer) runtimeForGateway(ctx context.Context, identity componentIdentity, runtimeKey string) (*api.Codespace, *api.GiteaSite, error) {
	if s.IdentityIndex == nil {
		return nil, nil, connect.NewError(connect.CodeUnavailable, "gateway runtime identity index is unavailable")
	}
	var rows api.CodespaceList
	if err := s.IdentityIndex.List(ctx, &rows, client.MatchingFields{RuntimeKeyIndex: runtimeKey}); err != nil {
		return nil, nil, gatewayReadError(err)
	}
	if len(rows.Items) != 1 {
		return nil, nil, connect.NewError(connect.CodeNotFound, "runtime is not available")
	}
	cs := &rows.Items[0]
	indexedUID := cs.UID
	if err := s.Client.Get(ctx, client.ObjectKeyFromObject(cs), cs); err != nil {
		return nil, nil, gatewayReadError(err)
	}
	if cs.UID != indexedUID || cs.RuntimeKey() != runtimeKey || !cs.DeletionTimestamp.IsZero() {
		return nil, nil, connect.NewError(connect.CodeNotFound, "runtime is not available")
	}
	var site api.GiteaSite
	if err := s.Client.Get(ctx, types.NamespacedName{Name: cs.Spec.Site.Name}, &site); err != nil {
		return nil, nil, gatewayReadError(err)
	}
	ready := gatewaySiteCondition(&site, types.UID(identity.UID))
	if site.UID != cs.Spec.Site.UID || ready == nil || ready.Status == metav1.ConditionFalse {
		return nil, nil, connect.NewError(connect.CodeNotFound, "runtime is not available")
	}
	if ready.Status != metav1.ConditionTrue {
		return nil, nil, connect.NewError(connect.CodeUnavailable, "site identity verification is pending")
	}
	return cs, &site, nil
}

func gatewayDenied(category string) *componentv1.AuthorizeGatewayResponse {
	return &componentv1.AuthorizeGatewayResponse{DeniedCategory: category}
}

func (s *ComponentServer) AuthorizeGateway(ctx context.Context, request *componentv1.AuthorizeGatewayRequest) (*componentv1.AuthorizeGatewayResponse, error) {
	identity, err := componentIdentityFromContext(ctx, configpkg.RoleGateway)
	if err != nil {
		return nil, err
	}
	var runtimeKey string
	switch value := request.Request.(type) {
	case *componentv1.AuthorizeGatewayRequest_OpenCode:
		open := value.OpenCode
		if strings.TrimSpace(open.Code) == "" || strings.TrimSpace(open.RuntimeKey) == "" || strings.TrimSpace(open.EndpointId) == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, "open code target is incomplete")
		}
		runtimeKey = open.RuntimeKey
	case *componentv1.AuthorizeGatewayRequest_PublicEndpoint:
		runtimeKey = value.PublicEndpoint.RuntimeKey
	case *componentv1.AuthorizeGatewayRequest_SshPublicKey:
		runtimeKey = value.SshPublicKey.RuntimeKey
	case *componentv1.AuthorizeGatewayRequest_EndpointSession:
		runtimeKey = value.EndpointSession.RuntimeKey
	case *componentv1.AuthorizeGatewayRequest_SshSession:
		runtimeKey = value.SshSession.RuntimeKey
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "gateway authorization request is missing")
	}
	cs, site, err := s.runtimeForGateway(ctx, identity, runtimeKey)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return gatewayDenied("runtime_unavailable"), nil
		}
		return nil, err
	}
	remote, err := s.Connections.ForSite(ctx, site)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
	}
	response := &componentv1.AuthorizeGatewayResponse{SiteUid: string(site.UID), RuntimeKey: runtimeKey}
	switch value := request.Request.(type) {
	case *componentv1.AuthorizeGatewayRequest_OpenCode:
		open := value.OpenCode
		result, err := remote.ValidateOpenToken(ctx, &codespacev1.ValidateOpenTokenRequest{Code: open.Code})
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
		}
		if allowed := result.GetAllowed(); allowed != nil {
			if allowed.CodespaceId != cs.Spec.CodespaceID || allowed.EndpointId != open.EndpointId {
				return gatewayDenied("target_mismatch"), nil
			}
			if s.Activity != nil {
				s.Activity.ObserveInteraction(string(site.UID), open.RuntimeKey, allowed.InteractionGeneration, time.Now())
			}
			return &componentv1.AuthorizeGatewayResponse{Allowed: true, SiteUid: string(site.UID), UserId: allowed.UserId, RuntimeKey: open.RuntimeKey, EndpointId: allowed.EndpointId}, nil
		}
		if denied := result.GetDenied(); denied != nil {
			return gatewayDenied(denied.Category), nil
		}
		return nil, connect.NewError(connect.CodeInternal, "gitea returned an invalid open authorization outcome")
	case *componentv1.AuthorizeGatewayRequest_PublicEndpoint:
		result, err := remote.ValidatePublicEndpoint(ctx, &codespacev1.ValidatePublicEndpointRequest{CodespaceId: cs.Spec.CodespaceID, EndpointId: value.PublicEndpoint.EndpointId})
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
		}
		response.Allowed, response.EndpointId = result.GetAllowed() != nil, value.PublicEndpoint.EndpointId
		if denied := result.GetDenied(); denied != nil {
			response.DeniedCategory = denied.Category
		}
	case *componentv1.AuthorizeGatewayRequest_SshPublicKey:
		result, err := remote.VerifySSHPublicKey(ctx, &codespacev1.VerifySSHPublicKeyRequest{CodespaceId: cs.Spec.CodespaceID, PublicKey: value.SshPublicKey.PublicKey})
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
		}
		if allowed := result.GetAllowed(); allowed != nil {
			response.Allowed, response.UserId = true, allowed.UserId
			if s.Activity != nil {
				s.Activity.ObserveInteraction(string(site.UID), runtimeKey, allowed.InteractionGeneration, time.Now())
			}
		}
		if denied := result.GetDenied(); denied != nil {
			response.DeniedCategory = denied.Category
		}
	case *componentv1.AuthorizeGatewayRequest_EndpointSession:
		if value.EndpointSession.SiteUid != string(site.UID) {
			return gatewayDenied("site_mismatch"), nil
		}
		result, err := remote.RevalidateGatewaySession(ctx, &codespacev1.RevalidateGatewaySessionRequest{Session: &codespacev1.RevalidateGatewaySessionRequest_Endpoint{Endpoint: &codespacev1.EndpointSessionBinding{UserId: value.EndpointSession.UserId, CodespaceId: cs.Spec.CodespaceID, EndpointId: value.EndpointSession.EndpointId}}})
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
		}
		response.Allowed, response.UserId, response.EndpointId = result.GetAllowed() != nil, value.EndpointSession.UserId, value.EndpointSession.EndpointId
		if denied := result.GetDenied(); denied != nil {
			response.DeniedCategory = denied.Category
		}
	case *componentv1.AuthorizeGatewayRequest_SshSession:
		if value.SshSession.SiteUid != string(site.UID) {
			return gatewayDenied("site_mismatch"), nil
		}
		result, err := remote.RevalidateGatewaySession(ctx, &codespacev1.RevalidateGatewaySessionRequest{Session: &codespacev1.RevalidateGatewaySessionRequest_Ssh{Ssh: &codespacev1.SSHSessionBinding{UserId: value.SshSession.UserId, CodespaceId: cs.Spec.CodespaceID}}})
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
		}
		response.Allowed, response.UserId = result.GetAllowed() != nil, value.SshSession.UserId
		if denied := result.GetDenied(); denied != nil {
			response.DeniedCategory = denied.Category
		}
	}
	return response, nil
}

func (s *ComponentServer) IssueAgentAccess(ctx context.Context, request *componentv1.IssueAgentAccessRequest) (*componentv1.IssueAgentAccessResponse, error) {
	identity, err := componentIdentityFromContext(ctx, configpkg.RoleGateway)
	if err != nil {
		return nil, err
	}
	if request.Capability == agentv1.AccessCapability_ACCESS_CAPABILITY_UNSPECIFIED {
		return nil, connect.NewError(connect.CodeInvalidArgument, "agent access request is invalid")
	}
	cs, site, err := s.runtimeForGateway(ctx, identity, request.RuntimeKey)
	if err != nil {
		return nil, err
	}
	// Tickets use live reads; snapshots may lag a stop or Pod replacement.
	route, err := runtimeRoute(ctx, s.Client, cs, site)
	if err != nil {
		return nil, gatewayReadError(err)
	}
	if route == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "runtime access target is unavailable")
	}
	if request.Capability == agentv1.AccessCapability_ACCESS_CAPABILITY_ENDPOINT {
		found := false
		for _, endpoint := range cs.Status.Target.Endpoints {
			found = found || endpoint.ID == request.EndpointId
		}
		if !found {
			return nil, connect.NewError(connect.CodeNotFound, "endpoint is not available")
		}
	} else if request.EndpointId != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "endpoint is only valid for endpoint access")
	}
	ticket, err := s.Tickets.Issue(cs, request.Capability, request.EndpointId, time.Minute)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	return &componentv1.IssueAgentAccessResponse{Runtime: route, Ticket: ticket}, nil
}
