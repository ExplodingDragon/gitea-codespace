// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package agent

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	codespacev1 "gitea.dev/codespace-proto-go/codespace/v1"
	"gitea.dev/codespace/devcontainer"
	"gitea.dev/codespace/internal/cgroup"
	"gitea.dev/codespace/internal/devcontainerruntime"
	"gitea.dev/codespace/internal/logbuffer"
	agentv1 "gitea.dev/codespace/internal/rpc/agent/v1"
	"gitea.dev/codespace/internal/runtimeendpoint"
	"gitea.dev/codespace/internal/runtimeplatform"
	"google.golang.org/protobuf/proto"
	"tags.cncf.io/container-device-interface/pkg/cdi"
)

const (
	runtimeVolume         = "/var/lib/codespace"
	runtimeRunDirectory   = "/run/codespace"
	runtimeGiteaTokenPath = runtimeRunDirectory + "/gitea-token"
	runtimeGitDirectory   = runtimeRunDirectory + "/git"
	workspaceRoot         = runtimeVolume + "/workspaces"
)

var commitPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}([0-9a-fA-F]{24})?$`)

// Runtime executes one Gitea lifecycle operation against the Pod-local Docker
// daemon. Persistent facts are owned by Journal; credentials stay in tmpfs.
type Runtime struct {
	Debug                      bool
	Isolation                  string
	ConnectionEnvironment      map[string]string
	Cgroup                     cgroup.Reader
	Journal                    *Journal
	PodUID                     string
	DockerDirectory            string
	IdentityDirectory          string
	DockerCertificateDirectory string
	Diagnostics                io.Writer
	DevContainer               devcontainerruntime.Configuration
	NativeDevices              *NativeDevices
	NativeConfiguration        *runtimeplatform.NativeConfiguration
	USBIP                      *USBIPRuntime
	forwards                   reverseForwards
	networkCtx                 context.Context
	cancelNetwork              context.CancelFunc
	lifecycleDone              <-chan struct{}
	postAttachTasks            sync.WaitGroup
	systemCABundlePath         string
	proxyCABundlePath          string
	outboundCABundlePath       string

	dockerMu       sync.Mutex
	docker         *DockerDaemon
	dockerStarted  chan struct{}
	dockerStopping bool

	mu              sync.RWMutex
	target          *agentv1.AccessTarget
	endpoints       []*codespacev1.RuntimeEndpoint
	endpointsLoaded bool
	targetChanged   chan struct{}
	secrets         map[string]string
	eventRedactor   *logbuffer.Redactor
	verificationKey []byte
}

func (r *Runtime) Execute(ctx context.Context, response *agentv1.ControlResponse, update func(*agentv1.AgentReport), stdout, stderr io.Writer) (returnErr error) {
	lifecycleDone := make(chan struct{})
	r.mu.Lock()
	r.lifecycleDone = lifecycleDone
	r.mu.Unlock()
	defer close(lifecycleDone)
	defer func() {
		if returnErr != nil || ctx.Err() != nil {
			r.closeNetworkAccess()
		}
		if returnErr != nil && r.Debug {
			writeFailureDiagnostics(stderr, r.Cgroup, r.Isolation == "kata")
		}
		if ctx.Err() != nil {
			// Cancellation ends this writer. Stop Docker before the worker releases
			// its journal lock and guest mounts.
			returnErr = errors.Join(returnErr, ctx.Err(), r.stopDocker())
		}
	}()
	if r.Journal == nil || r.PodUID == "" || response == nil || response.Operation == nil || response.Runtime == nil {
		return fmt.Errorf("runtime execution input is incomplete")
	}
	if response.Access != nil {
		r.mu.Lock()
		r.eventRedactor = logbuffer.NewRedactor(logCredentials(response))
		r.mu.Unlock()
	}
	_, _ = fmt.Fprintln(stdout, "[INFO] [runtime] Preparing trust and container engine")
	trust, err := r.prepareRuntimeTrust(response.Runtime)
	if err != nil {
		return err
	}
	if err := trust.configureClients(); err != nil {
		return fmt.Errorf("configure runtime HTTPS clients: %w", err)
	}
	if response.Operation.GetCreate() != nil || response.Operation.GetResume() != nil {
		nativeDevices, err := prepareNativeDevices(r.NativeConfiguration, cdi.DefaultSpecDirs, nativeCDISpecDirectory)
		if err != nil {
			return fmt.Errorf("prepare native devices: %w", err)
		}
		r.NativeDevices = nativeDevices
	}
	if err := r.ensureDocker(ctx, response.Runtime.Cache, trust); err != nil {
		return err
	}
	operation := response.Operation
	if len(response.AccessVerificationKey) > 0 {
		if len(response.AccessVerificationKey) != ed25519.PublicKeySize {
			return fmt.Errorf("manager access verification key is invalid")
		}
		r.mu.Lock()
		r.verificationKey = append(r.verificationKey[:0], response.AccessVerificationKey...)
		r.mu.Unlock()
	}
	started, err := r.Journal.BeginOperation(operation.OperationRversion, time.Now().Unix())
	if err != nil {
		return err
	}
	report := func(stage codespacev1.RuntimeBootStage, target *agentv1.AccessTarget) {
		if update == nil {
			return
		}
		update(&agentv1.AgentReport{
			OperationRversion: operation.OperationRversion,
			Boot: &codespacev1.RuntimeBoot{
				OperationRversion: operation.OperationRversion,
				Stage:             stage, StartedUnix: started, LastUpdateUnix: time.Now().Unix(),
			},
			Target: target,
		})
	}
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_PREPARE_RUNTIME, nil)

	executor := &Executor{Journal: r.Journal, PodUID: r.PodUID, Stdout: stdout, Stderr: stderr}
	switch {
	case operation.GetCreate() != nil:
		return r.create(ctx, executor, response, trust, report, stdout, stderr)
	case operation.GetResume() != nil:
		return r.resume(ctx, executor, response, trust, report)
	case operation.GetStop() != nil || operation.GetDelete() != nil:
		// Kubernetes removes the Pod before deleting its PVC. If the control
		// message arrives first, stopping Docker resources shortens shutdown.
		request := devcontainerruntime.Request{
			Debug: r.Debug, Action: "delete", OwnerID: r.Journal.record.Identity.ResourceUID,
			OperationVersion: operation.OperationRversion, USBIP: r.usbIPContainerConfiguration(),
			BeforeContainerStop: r.closeNetworkAccess,
		}
		if operation.GetStop() != nil {
			request.Action, request.DevContainer = "stop", r.DevContainer
		}
		_, err := executor.Apply(ctx, request)
		return err
	default:
		return fmt.Errorf("runtime operation is not executable by the Agent")
	}
}

func (r *Runtime) ensureDocker(ctx context.Context, cache *agentv1.RuntimeCache, trust runtimeTrust) error {
	r.dockerMu.Lock()
	defer r.dockerMu.Unlock()
	if r.dockerStopping {
		return errors.New("docker daemon is shutting down")
	}
	registries, err := dockerRegistryHosts(cache, trust.giteaURL)
	if err != nil {
		return err
	}
	certificateDirectory := r.DockerCertificateDirectory
	if certificateDirectory == "" {
		certificateDirectory = "/etc/docker/certs.d"
	}
	for registry := range registries {
		directory := filepath.Join(certificateDirectory, registry)
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return fmt.Errorf("create Docker registry trust directory: %w", err)
		}
		if err := replaceCAFile(filepath.Join(directory, "ca.crt"), trust.caBundle); err != nil {
			return fmt.Errorf("install Docker registry CA bundle: %w", err)
		}
	}
	if r.docker != nil {
		select {
		case <-r.docker.Done():
			return errors.Join(errors.New("docker daemon has exited"), r.docker.err)
		default:
			return nil
		}
	}
	directory := r.DockerDirectory
	if directory == "" {
		directory = runtimeVolume
	}
	cdiSpecDirectory := ""
	if r.NativeDevices != nil {
		cdiSpecDirectory = r.NativeDevices.CDISpecDirectory
	}
	daemon, err := StartDocker(ctx, directory, cdiSpecDirectory, r.Isolation, r.Cgroup, trust.caBundlePath, r.Diagnostics)
	if err != nil {
		return err
	}
	r.docker = daemon
	if r.dockerStarted != nil {
		close(r.dockerStarted)
	}
	return nil
}

// MonitorDocker joins the worker's lifetime after its first operation starts
// Docker. An unexpected daemon exit ends the writer even while it is idle.
func (r *Runtime) MonitorDocker(ctx context.Context) error {
	r.dockerMu.Lock()
	if r.dockerStarted == nil {
		r.dockerStarted = make(chan struct{})
		if r.docker != nil {
			close(r.dockerStarted)
		}
	}
	started := r.dockerStarted
	r.dockerMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-started:
	}
	r.dockerMu.Lock()
	daemon := r.docker
	r.dockerMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-daemon.Done():
	}
	r.dockerMu.Lock()
	expected := r.dockerStopping
	r.dockerMu.Unlock()
	if expected {
		return nil
	}
	r.closeNetworkAccess()
	return errors.Join(errors.New("docker daemon exited unexpectedly"), daemon.err)
}

func (r *Runtime) stopDocker() error {
	r.dockerMu.Lock()
	docker := r.docker
	r.dockerStopping = true
	r.dockerMu.Unlock()
	if docker == nil {
		return nil
	}
	return docker.Close()
}

// Close stops the Runtime-owned Docker daemon and releases Agent-owned USB/IP
// mounts before the worker exits.
func (r *Runtime) Close() error {
	r.closeNetworkAccess()
	dockerErr := r.stopDocker()
	if r.USBIP == nil {
		return dockerErr
	}
	return errors.Join(dockerErr, r.USBIP.Close())
}

func (r *Runtime) create(ctx context.Context, executor *Executor, response *agentv1.ControlResponse, trust runtimeTrust, report func(codespacev1.RuntimeBootStage, *agentv1.AccessTarget), stdout, stderr io.Writer) error {
	operation, payload, access := response.Operation, response.Operation.GetCreate(), response.Access
	if access == nil || payload.Repository == nil || payload.GitIdentity == nil || payload.DevContainer == nil {
		return fmt.Errorf("create input is incomplete")
	}
	if payload.Repository.RepositoryId <= 0 || payload.GitIdentity.UserId <= 0 || !commitPattern.MatchString(payload.Repository.CommitSha) {
		return fmt.Errorf("create repository identity is invalid")
	}
	username := runtimeUserName(payload.GitIdentity.GiteaUsername)
	_, _ = fmt.Fprintln(stdout, "[INFO] [runtime] Preparing runtime user and repository access")
	hostUser, err := ensureRuntimeUser(username, nil)
	if err != nil {
		return err
	}
	if err := r.saveHostUser(hostUser); err != nil {
		return err
	}
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_INITIALIZE_SYSTEM, nil)
	if err := trust.verifyAccessURL(access.GiteaServerUrl); err != nil {
		return err
	}
	secrets, err := r.prepareAccess(access, response.Runtime.GitSshKeyType, hostUser)
	if err != nil {
		return err
	}
	workspace, err := repositoryWorkspace(payload.Repository)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "[INFO] [repository] Preparing repository workspace")
	if err := ensureWorkspace(ctx, operation, payload.Repository, hostUser, trust, stdout, stderr); err != nil {
		return err
	}
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_PREPARE_WORKSPACE, nil)
	source := devcontainer.Source{}
	switch value := payload.DevContainer.Source.(type) {
	case *codespacev1.DevContainerConfiguration_RepositoryPath:
		source.Path = strings.TrimSpace(value.RepositoryPath)
	case *codespacev1.DevContainerConfiguration_TemplateContent:
		source.Content = strings.TrimSpace(value.TemplateContent)
	default:
		return fmt.Errorf("create Dev Container source is invalid")
	}
	if (source.Path == "") == (source.Content == "") {
		return fmt.Errorf("create Dev Container source must select one value")
	}
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_START_ENVIRONMENT, nil)
	cache := devcontainer.CacheOptions{CABundlePEM: append([]byte(nil), trust.caBundle...)}
	var cacheCredentials map[string]*agentv1.RegistryCredential
	if value := response.Runtime.Cache; value != nil {
		cache.BuildRegistry, cache.BuildScope = value.BuildRegistry, value.BuildScope
		cache.Mirrors = maps.Clone(value.Mirrors)
		cacheCredentials = value.Credentials
	}
	cleanupCredentials, err := prepareDockerCredentials(runtimeDockerConfigDirectory, cacheCredentials)
	if err != nil {
		return err
	}
	if len(cacheCredentials) > 0 {
		cache.Credentials = make(map[string]devcontainer.RegistryCredential, len(cacheCredentials))
		for registry, credential := range cacheCredentials {
			cache.Credentials[strings.TrimSpace(registry)] = devcontainer.RegistryCredential{
				Username: strings.TrimSpace(credential.Username),
				Password: credential.Password,
			}
		}
	}
	outcome, applyErr := executor.Apply(ctx, devcontainerruntime.Request{
		StartUSBNetworkDelivery: r.USBIP.StartNetworkDelivery,
		Ready: func(outcome *devcontainerruntime.Outcome) error {
			endpoints, _, err := devcontainerruntime.ConfiguredEndpoints(outcome.Environment)
			if err == nil {
				err = r.replaceConfiguredEndpoints(endpoints)
			}
			if err != nil {
				return err
			}
			return r.publishAccess(operation.OperationRversion, outcome, secrets, report, stdout)
		},
		Debug: r.Debug, HostCgroup: &r.Cgroup,
		Action: "create", OwnerID: r.Journal.record.Identity.ResourceUID,
		OperationVersion: operation.OperationRversion, Workspace: workspace, Source: source, HostUser: hostUser,
		GitUserName: strings.TrimSpace(payload.GitIdentity.GiteaUsername), GitUserEmail: strings.TrimSpace(payload.GitIdentity.GitUserEmail),
		GiteaURL: trust.giteaURL, LocalEnvironment: runtimeLocalEnvironment(hostUser, trust), Secrets: secrets, Cache: cache, DevContainer: r.DevContainer, Native: r.nativeContainerConfiguration(), USBIP: r.usbIPContainerConfiguration(),
	})
	cleanupErr := cleanupCredentials()
	if applyErr != nil || cleanupErr != nil {
		return errors.Join(applyErr, cleanupErr)
	}
	if outcome.WebIDEStarted {
		r.startPostAttach(context.WithoutCancel(ctx), outcome.Environment, secrets, operation.OperationRversion)
	}
	return nil
}

func (r *Runtime) resume(ctx context.Context, executor *Executor, response *agentv1.ControlResponse, trust runtimeTrust, report func(codespacev1.RuntimeBootStage, *agentv1.AccessTarget)) error {
	if response.Access == nil {
		return fmt.Errorf("resume access material is missing")
	}
	_, _ = fmt.Fprintln(executor.Stdout, "[INFO] [runtime] Restoring runtime user and repository access")
	hostUser, err := r.loadHostUser()
	if err != nil {
		return err
	}
	if _, err := ensureRuntimeUser(hostUser.Name, &hostUser); err != nil {
		return err
	}
	if err := trust.verifyAccessURL(response.Access.GiteaServerUrl); err != nil {
		return err
	}
	secrets, err := r.prepareAccess(response.Access, response.Runtime.GitSshKeyType, hostUser)
	if err != nil {
		return err
	}
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_INITIALIZE_SYSTEM, nil)
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_PREPARE_WORKSPACE, nil)
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_START_ENVIRONMENT, nil)
	outcome, err := executor.Apply(ctx, devcontainerruntime.Request{
		StartUSBNetworkDelivery: r.USBIP.StartNetworkDelivery,
		Ready: func(outcome *devcontainerruntime.Outcome) error {
			return r.publishAccess(response.Operation.OperationRversion, outcome, secrets, report, executor.Stdout)
		},
		Debug:  r.Debug,
		Action: "resume", OwnerID: r.Journal.record.Identity.ResourceUID,
		OperationVersion: response.Operation.OperationRversion, HostUser: hostUser, GiteaURL: trust.giteaURL, LocalEnvironment: runtimeLocalEnvironment(hostUser, trust), Secrets: secrets, DevContainer: r.DevContainer, Native: r.nativeContainerConfiguration(), USBIP: r.usbIPContainerConfiguration(),
	})
	if err != nil {
		return err
	}
	if outcome.WebIDEStarted {
		r.startPostAttach(context.WithoutCancel(ctx), outcome.Environment, secrets, response.Operation.OperationRversion)
	}
	return nil
}

func (r *Runtime) publishAccess(version int64, outcome *devcontainerruntime.Outcome, secrets map[string]string, report func(codespacev1.RuntimeBootStage, *agentv1.AccessTarget), stdout io.Writer) error {
	_, _ = fmt.Fprintln(stdout, "[INFO] [runtime] Publishing workspace access")
	target, err := r.accessTarget(version, outcome.Environment, outcome.WebIDEStarted)
	if err != nil {
		return err
	}
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_PUBLISH_READY, target)
	r.setAccessState(target, secrets)
	report(codespacev1.RuntimeBootStage_RUNTIME_BOOT_STAGE_READY, target)
	return nil
}

func (r *Runtime) nativeContainerConfiguration() devcontainerruntime.NativeContainerConfiguration {
	if r.NativeDevices == nil {
		return devcontainerruntime.NativeContainerConfiguration{}
	}
	return r.NativeDevices.DevContainer
}

func (r *Runtime) usbIPContainerConfiguration() devcontainerruntime.USBIPContainerConfiguration {
	if r.USBIP == nil || !r.USBIP.Enabled() {
		return devcontainerruntime.USBIPContainerConfiguration{}
	}
	return devcontainerruntime.USBIPContainerConfiguration{Enabled: true, DeviceRoot: USBIPDeviceRootPath, DevptsRoot: USBIPDevptsPath}
}

func (r *Runtime) closeNetworkAccess() {
	r.USBIP.StopNetworkDelivery()
	r.mu.Lock()
	r.target = nil
	if r.cancelNetwork != nil {
		r.cancelNetwork()
		r.networkCtx, r.cancelNetwork = nil, nil
	}
	r.forwards.close()
	r.mu.Unlock()
	r.postAttachTasks.Wait()
}

func (r *Runtime) setAccessState(target *agentv1.AccessTarget, secrets map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.target != nil && (r.target.PrimaryContainerId != target.PrimaryContainerId || r.target.Version != target.Version) {
		if r.cancelNetwork != nil {
			r.cancelNetwork()
			r.networkCtx, r.cancelNetwork = nil, nil
		}
		r.forwards.close()
	}
	r.target = proto.Clone(target).(*agentv1.AccessTarget)
	r.secrets = maps.Clone(secrets)
}

func (r *Runtime) accessTarget(version int64, state *devcontainer.State, publishWebIDEEndpoint bool) (*agentv1.AccessTarget, error) {
	if err := state.Validate(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.loadEndpointsLocked(); err != nil {
		return nil, err
	}
	_, containers, err := devcontainerruntime.ConfiguredEndpoints(state)
	if err != nil {
		return nil, err
	}
	return accessTargetForContainer(version, state.PrimaryContainerID, state.WorkspaceFolder, publishWebIDEEndpoint, r.endpoints, containers), nil
}

func accessTargetForContainer(version int64, primaryContainerID, workspaceFolder string, publishWebIDEEndpoint bool, endpoints []*codespacev1.RuntimeEndpoint, containers map[string]string) *agentv1.AccessTarget {
	target := &agentv1.AccessTarget{Version: version, PrimaryContainerId: primaryContainerID, WorkspaceFolder: workspaceFolder, Ready: true}
	if publishWebIDEEndpoint {
		target.Endpoints = append(target.Endpoints, &agentv1.EndpointTarget{
			Endpoint:    &codespacev1.RuntimeEndpoint{EndpointId: runtimeendpoint.WorkspaceEndpointID, Label: runtimeendpoint.WorkspaceEndpointLabel},
			ContainerId: primaryContainerID, Port: runtimeendpoint.WorkspaceEndpointPort,
		})
	}
	for _, endpoint := range endpoints {
		containerID := containers[endpoint.EndpointId]
		if containerID == "" {
			containerID = primaryContainerID
		}
		target.Endpoints = append(target.Endpoints, &agentv1.EndpointTarget{
			Endpoint: proto.Clone(endpoint).(*codespacev1.RuntimeEndpoint), ContainerId: containerID, Port: endpoint.Port,
		})
	}
	return target
}
