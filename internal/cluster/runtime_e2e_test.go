// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cluster

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitea.dev/codespace/internal/agent"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestKubernetesE2EDockerPersistence verifies the runtime/storage combination,
// independently of the Manager's lifecycle and access implementations.
func TestKubernetesE2EDockerPersistence(t *testing.T) {
	requireE2E(t)
	devContainerTest, err := filepath.Abs(requireE2EEnvironment(t, "CODESPACE_E2E_DEVCONTAINER_TEST_BINARY"))
	require.NoError(t, err)
	_, err = os.Stat(devContainerTest)
	require.NoError(t, err)
	agentTest := requireE2EEnvironment(t, "CODESPACE_E2E_AGENT_TEST_BINARY")
	_, err = os.Stat(agentTest)
	require.NoError(t, err)
	runtime := requireE2ERuntime(t)
	cluster := newE2ECluster(t, 75*time.Minute)
	ns := cluster.createNamespace(t, "runtime-e2e")
	volumeMode := corev1.PersistentVolumeFilesystem
	if runtime.isolation == "kata" {
		volumeMode = corev1.PersistentVolumeBlock
	}
	volume := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: ns.Name},
		Spec:       corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, VolumeMode: ptr.To(volumeMode), StorageClassName: ptr.To(runtime.storageClass), Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("6Gi")}}},
	}
	require.NoError(t, cluster.Create(cluster.ctx, volume))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "docker", Namespace: ns.Name},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: ptr.To(false), EnableServiceLinks: ptr.To(false), RestartPolicy: corev1.RestartPolicyNever, TerminationGracePeriodSeconds: ptr.To(int64(60)),
			Containers: []corev1.Container{{
				Name: "docker", Image: runtime.platformImage, ImagePullPolicy: corev1.PullNever,
				Command: []string{"sh", "-ec"},
				Args: []string{`while [ ! -x /agent-runtime.test ]; do sleep 0.1; done
exec /agent-runtime.test -test.run=^TestAgentE2EDockerRuntime$ -test.v -test.timeout=0`},
				Env: []corev1.EnvVar{
					{Name: "CODESPACE_E2E", Value: "1"},
					{Name: "CODESPACE_RUNTIME_ISOLATION", Value: runtime.isolation},
					{Name: "DOCKER_HOST", Value: agent.DockerHost},
				},
				Resources:    corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("1Gi")}},
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/var/lib/codespace"}},
			}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: volume.Name}}}},
		},
	}
	if runtime.runtimeClass != "" {
		pod.Spec.RuntimeClassName = ptr.To(runtime.runtimeClass)
	}
	if proxy := strings.TrimSpace(os.Getenv("CODESPACE_E2E_HTTP_PROXY")); proxy != "" {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, []corev1.EnvVar{
			{Name: "HTTP_PROXY", Value: proxy},
			{Name: "HTTPS_PROXY", Value: proxy},
			{Name: "http_proxy", Value: proxy},
			{Name: "https_proxy", Value: proxy},
		}...)
	}
	if runtime.isolation == "kata" {
		pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(true)}
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: "CODESPACE_DATA_DEVICE", Value: "/dev/codespace-data"})
		pod.Spec.Containers[0].VolumeMounts = nil
		pod.Spec.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: "data", DevicePath: "/dev/codespace-data"}}
	} else if runtime.isolation == "sysbox" {
		pod.Spec.HostUsers = ptr.To(false)
		pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))}
	} else {
		configureNativeRuntimePod(pod, runtime.environmentConfiguration().Native)
	}
	configureRuntimeTUN(pod, runtime.isolation)
	prototype := pod.DeepCopy()
	if runtime.isolation == "kata" {
		pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: "CODESPACE_E2E_INITIALIZE_VOLUME", Value: "1"})
	}
	execPod := func(ctx context.Context, input io.Reader, args ...string) (string, error) {
		commandArgs := []string{"exec", "-n", ns.Name, pod.Name}
		if input != nil {
			commandArgs = append(commandArgs, "-i")
		}
		commandArgs = append(append(commandArgs, "--"), args...)
		command := exec.CommandContext(ctx, "kubectl", commandArgs...)
		command.WaitDelay = time.Second
		command.Stdin = input
		output, err := command.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("kubectl exec: %w: %s", err, output)
		}
		return strings.TrimSpace(string(output)), nil
	}
	awaitDocker := func() {
		t.Helper()
		installed := false
		// Scheduling and installing the fixture share a startup budget; only
		// status and health probes use the shorter per-request deadline.
		err := wait.PollUntilContextTimeout(cluster.ctx, 500*time.Millisecond, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
			attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := cluster.Get(attempt, client.ObjectKeyFromObject(pod), pod)
			cancel()
			if err != nil {
				return false, err
			}
			if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
				return false, fmt.Errorf("runtime Pod terminated: %s", pod.Status.Phase)
			}
			if pod.Status.Phase != corev1.PodRunning {
				return false, nil
			}
			if !installed {
				copy := exec.CommandContext(ctx, "kubectl", "cp", agentTest, ns.Name+"/"+pod.Name+":/agent-runtime.partial")
				copy.WaitDelay = time.Second
				output, err := copy.CombinedOutput()
				if err != nil {
					return false, fmt.Errorf("install Runtime test binary: %w: %s", err, output)
				}
				if _, err := execPod(ctx, nil, "mv", "/agent-runtime.partial", "/agent-runtime.test"); err != nil {
					return false, err
				}
				installed = true
			}
			attempt, cancel = context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, err = execPod(attempt, nil, "docker", "info")
			return err == nil, nil
		})
		if err != nil {
			diagnostics, cancel := context.WithTimeout(context.WithoutCancel(cluster.ctx), 10*time.Second)
			defer cancel()
			for _, args := range [][]string{{"get", "pod", pod.Name, "-o", "yaml"}, {"logs", pod.Name, "--all-containers", "--tail=200"}} {
				command := exec.CommandContext(diagnostics, "kubectl", append([]string{"-n", ns.Name}, args...)...)
				command.WaitDelay = time.Second
				output, diagnosticErr := command.CombinedOutput()
				t.Logf("%v: %v\n%s", args, diagnosticErr, output)
			}
			t.Fatalf("Docker did not become ready: %v", err)
		}
	}
	require.NoError(t, cluster.Create(cluster.ctx, pod))
	awaitDocker()
	node := &corev1.Node{}
	require.NoError(t, cluster.Get(cluster.ctx, client.ObjectKey{Name: pod.Spec.NodeName}, node))
	switch runtime.isolation {
	case "kata":
		guestKernel, err := execPod(cluster.ctx, nil, "uname", "-r")
		require.NoError(t, err)
		require.NotEqual(t, node.Status.NodeInfo.KernelVersion, guestKernel, "Kata RuntimeClass must use a guest kernel")
	case "sysbox":
		uidMap, err := execPod(cluster.ctx, nil, "cat", "/proc/self/uid_map")
		require.NoError(t, err)
		fields := strings.Fields(uidMap)
		require.GreaterOrEqual(t, len(fields), 3)
		require.Equal(t, "0", fields[0])
		require.NotEqual(t, "0", fields[1], "Sysbox RuntimeClass must isolate the container root user")
	case "native":
		require.Nil(t, pod.Spec.RuntimeClassName)
		_, err = execPod(cluster.ctx, nil, "sh", "-ec", `test -c /dev/fuse
case "$E2E_FUSE_DEVICE_IDS" in fuse0|fuse1) ;; *) exit 1 ;; esac`)
		require.NoError(t, err)
	}
	output, err := execPod(cluster.ctx, nil, "docker", "info", "--format", "{{.Driver}} {{.DockerRootDir}} {{json .DriverStatus}}")
	require.NoError(t, err)
	require.Contains(t, output, "overlayfs /var/lib/codespace/docker")
	require.Contains(t, output, "io.containerd.snapshotter.v1")
	_, err = execPod(cluster.ctx, nil, "docker", "pull", "busybox:1.37.0")
	require.NoError(t, err)
	containerID, err := execPod(cluster.ctx, nil, "docker", "run", "--name", "persistent", "--pull=never", "-v", "/var/lib/codespace/workspaces:/workspace", "-d", "busybox:1.37.0", "sleep", "3600")
	require.NoError(t, err)
	_, err = execPod(cluster.ctx, bytes.NewBufferString("workspace-proof"), "docker", "exec", "-i", "persistent", "sh", "-c", "cat > /workspace/proof")
	require.NoError(t, err)
	_, err = execPod(cluster.ctx, bytes.NewBufferString("layer-proof"), "docker", "exec", "-i", "persistent", "sh", "-c", "cat > /proof")
	require.NoError(t, err)
	_, err = execPod(cluster.ctx, nil, "docker", "stop", "persistent")
	require.NoError(t, err)
	oldUID := pod.UID
	require.NoError(t, cluster.Delete(cluster.ctx, pod, client.Preconditions{UID: &oldUID}))
	require.NoError(t, wait.PollUntilContextTimeout(cluster.ctx, 200*time.Millisecond, 90*time.Second, true, func(ctx context.Context) (bool, error) {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := cluster.Get(attempt, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}))
	pod = prototype
	require.NoError(t, cluster.Create(cluster.ctx, pod))
	require.NotEqual(t, oldUID, pod.UID)
	awaitDocker()
	output, err = execPod(cluster.ctx, nil, "docker", "inspect", "--format", "{{.Id}}", "persistent")
	require.NoError(t, err)
	require.Equal(t, containerID, output)
	_, err = execPod(cluster.ctx, nil, "docker", "start", "persistent")
	require.NoError(t, err)
	output, err = execPod(cluster.ctx, nil, "docker", "exec", "persistent", "cat", "/workspace/proof", "/proof")
	require.NoError(t, err)
	require.Equal(t, "workspace-prooflayer-proof", output)

	command := exec.CommandContext(cluster.ctx, "kubectl", "cp", devContainerTest, ns.Name+"/docker:/devcontainer.test")
	copyOutput, err := command.CombinedOutput()
	require.NoError(t, err, "%s", copyOutput)
	command = exec.CommandContext(cluster.ctx, "kubectl", "exec", "-n", ns.Name, pod.Name, "--", "sh", "-ec", `
mkdir -p /var/lib/codespace/e2e-home /var/lib/codespace/e2e-tmp
chown -R 1000:1000 /var/lib/codespace/e2e-home /var/lib/codespace/e2e-tmp
chmod 0755 /run/codespace
chmod 0666 /run/codespace/docker.sock
exec setpriv --reuid=1000 --regid=1000 --clear-groups \
  env HOME=/var/lib/codespace/e2e-home USER=codespace TMPDIR=/var/lib/codespace/e2e-tmp CODESPACE_E2E=1 \
  /devcontainer.test -test.run '^TestDockerE2E' -test.v -test.timeout=70m`)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		diagnostics, cancel := context.WithTimeout(context.WithoutCancel(cluster.ctx), 5*time.Second)
		defer cancel()
		output, diagnosticErr := execPod(diagnostics, nil, "dmesg")
		t.Logf("guest kernel log: %v\n%s", diagnosticErr, output)
		t.Fatalf("Dev Container tests failed: %v", err)
	}
}
