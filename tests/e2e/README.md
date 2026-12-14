# Kubernetes E2E tests

The suite runs Manager, Gateway, image mirror, build cache, Agent, storage, and
Dev Container workloads against a small Gitea protocol fixture. A deterministic Web IDE image
tests the provider contract independently of editor releases. CI runs Kata,
Sysbox, and Native variants on fresh single-node k3s workers.

Use the [development guide](../../DEVELOPMENT.md) for ordinary non-E2E checks.
Run the commands below from the repository root.

## Prepare a worker

Use a dedicated Linux amd64 k3s test worker with the selected runtime and StorageClass
installed, meeting the [deployment requirements](../../charts/gitea-codespace/README.md#requirements).
The standard `make images` path below builds the platform image for amd64.
The harness imports images through local k3s containerd and, for
Native tests, registers local Device Plugins. `KUBECONFIG` selects Kubernetes
API access; those host operations still run on the machine invoking the harness.

Use a dedicated test cluster and stop other Codespace Manager installations
before the run. The test's Manager must be the only active control plane:
GiteaSite and EnvironmentTemplate are cluster-scoped, so a separate test
namespace alone does not isolate them from another Manager installation.

Complete the repository's development setup and install Docker, kubectl,
Helm, and GNU coreutils (`timeout`). The test process needs sudo access to k3s
and, for Native tests, the worker's device-plugin directories. Prepare runtime
and storage according to
the [operator guide](../../charts/gitea-codespace/README.md#choose-a-workspace-runtime).
The ordinary Kata suite uses the selected RuntimeClass without requiring USB/IP.
To also exercise imported devices, complete the USB/IP preparation below.

The CI Kata setup enables block-device direct I/O for both QEMU handlers while
preserving flush requests. Existing test workers need the same
[Kata storage configuration](../../charts/gitea-codespace/README.md#choose-a-workspace-runtime)
to avoid host writeback cache exhausting the Pod limit during nested builds.

The Internet access test opens a direct TCP connection to `1.1.1.1:443` from a
Runtime Pod. The fixtures also need access to their registries and package
sources. If downloads in the Docker persistence test require a proxy, export
`CODESPACE_E2E_HTTP_PROXY=http://proxy.example:3128`. Only that test's Pod
receives the proxy settings; the direct TCP check still needs its own route.

## Build and run

Build the platform and fake Web IDE. Import the platform image and select its
digest so test Pods run the exact build under review:

```sh
make images e2e-web-ide-image

docker save gitea-codespace:local -o .tmp/platform-image.tar
sudo k3s ctr --namespace k8s.io images import .tmp/platform-image.tar
image_tag=docker.io/library/gitea-codespace:local
image_digest=$(sudo k3s ctr --namespace k8s.io images list | awk -v ref="$image_tag" '$1 == ref {print $3}')
image_reference="${image_tag%:*}@$image_digest"
sudo k3s ctr --namespace k8s.io images tag --local --force "$image_tag" "$image_reference"
```

Set the kubeconfig and addresses, replacing the placeholders for this worker:

```sh
export KUBECONFIG=/path/to/test-kubeconfig
export CODESPACE_E2E_GITEA_LISTEN='<host-and-port-reachable-from-the-cluster>'
export CODESPACE_E2E_NODE_ADDRESS='<worker-address-reachable-from-the-test-process>'

make test-e2e \
  CODESPACE_IMAGE="$image_reference" \
  KUBERNETES_RUNTIME_ISOLATION=sysbox \
  KUBERNETES_RUNTIME_CLASS=sysbox-runc \
  KUBERNETES_STORAGE_CLASS='<storage-class>'
```

The example selects Sysbox. For Kata, use `KUBERNETES_RUNTIME_ISOLATION=kata`
and the installed Kata RuntimeClass. For Native, use
`KUBERNETES_RUNTIME_ISOLATION=native` and `KUBERNETES_RUNTIME_CLASS=` because
that mode uses the node's default CRI runtime. All variants need a compatible
StorageClass. The harness imports the fake Web IDE image built by the first
command.

## Prepare Kata USB/IP tests

Use a Kata guest kernel with the [required USB/IP capabilities](../../charts/gitea-codespace/README.md#enable-kata-usbip).
The test uses a virtual CDC ACM serial device, so the guest also needs that
driver. Install Rust with Cargo and the libusb development package on the test
worker, then set:

```sh
export CODESPACE_E2E_USBIP=1
export CODESPACE_E2E_USBIP_RUNTIME_CLASS='<usbip-runtime-class>'
export CODESPACE_E2E_USBIP_KERNEL_RELEASE='<guest-kernel-release>'
```

The harness builds the pinned virtual-device fixture with its lockfile and
starts and stops it for the run. Set `CODESPACE_E2E_USBIP_FIXTURE` to an existing
fixture executable to reuse a local build.

With `CODESPACE_E2E_USBIP=1`, the harness first runs the ordinary lifecycle with
`KUBERNETES_RUNTIME_CLASS`, then reuses that lifecycle test with the USB/IP class
and device fixture. CI selects the default Kata QEMU class for the first run
and the custom kernel for the second, so USB support cannot mask a default-kernel
regression. Leave the USB/IP variables unset to run only the ordinary suite.

On an amd64 worker with the kernel build dependencies installed, build and
verify the same guest kernel used by CI:

```sh
tests/e2e/build-kata-kernel.sh .tmp/kata-kernel
tests/e2e/build-kata-kernel.sh --verify .tmp/kata-kernel
```

See [`ci.yml`](../../.github/workflows/ci.yml) for the dependency installation
commands and cache configuration, and [`setup-k3s.sh`](setup-k3s.sh) for the
separate USB/IP RuntimeClass on disposable workers. Existing clusters need the
resulting kernel installed and selected by their Kata handler before running
the test.

## Test coverage

The component test scales the build cache down and back up while checking that
the image mirror retains a valid writer lease. After a Manager leader change,
both registries must renew their leases with the same writer identities. The
lifecycle test pulls an OCI Feature through the mirror and publishes the
resulting image and BuildKit cache to the build cache.

Each runtime runs the shared lifecycle, network isolation, Docker persistence,
SSH forwarding, and fake Web IDE scenarios. The SSH checks exercise TUN/TAP,
veth, bridges, and named network namespaces before and after resume. Agent tests
also move interfaces between isolated namespaces with conflicting names and
check Native network sysctl mounts. Runtime-specific fixtures add:

| Runtime | Additional coverage |
| --- | --- |
| Kata | Default-kernel lifecycle and raw block volume recovery; the USB/IP run adds hotplug, non-root serial I/O through two virtual device servers, and device-change logs delivered to Gitea |
| Sysbox | User-namespace isolation with a filesystem PVC |
| Native | Environment-selected CDI, device-node-selected CDI, and manual propagation using local Device Plugins, FUSE, and restricted null-device nodes |

The [test design](https://github.com/ExplodingDragon/gitea-dev/blob/main/src/codespace/implementation.md#真实环境验证)
describes the lifecycle and recovery guarantees exercised by these scenarios.

Driver compilation, namespace delivery checks, and the virtual serial fixture
do not replace physical-device validation. Follow the [operator guide](../../charts/gitea-codespace/README.md#enable-kata-usbip)
to verify the intended devices and application access.

## Diagnostics and cleanup

The harness writes artifacts under `.tmp/e2e/<run-id>` by default. To set
`CODESPACE_E2E_ARTIFACTS`, choose a dedicated directory: the harness removes it
after a successful run and cleanup, and retains it on failure.

Kubernetes test stages save their output under `diagnostics/`, including live
nested Docker build output. Before cleanup, failures also capture Pod status,
events, and the last 1000 lines of each container's current and previous logs
when available. The persistence test reads guest kernel messages after failure
only while its Pod remains reachable. Namespace discovery and individual
diagnostic requests have deadlines so an unavailable cluster does not leave
collection waiting indefinitely on one request.
CI adds host kernel, Kata, and containerd logs to distinguish an OOM kill,
runtime exit, or test assertion failure. Inspect this evidence before
attributing a failure to product behavior; registry connectivity and runtime
installation are test prerequisites.

On exit, the harness removes the resources it created and stops its local
fixture and port-forward processes. The cluster and its runtime/storage
installation remain available for another run. After an interrupted process,
identify residual resources by the `codespace.gitea.dev/e2e-run` label and
the run ID before cleaning them up.
