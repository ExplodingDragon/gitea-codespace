# Kubernetes E2E tests

The suite runs Manager, Gateway, image mirror, build cache, Agent, storage, and
Dev Container workloads against a small Gitea protocol fixture. A deterministic
Web IDE image tests the provider contract independently of editor releases.
CI runs Kata, Sysbox, and Native variants on fresh single-node k3s workers.

Use the [development guide](../../DEVELOPMENT.md) for ordinary non-E2E checks.
Run the commands below from the repository root.

## Prepare a worker

Run on a dedicated single-node Linux amd64 k3s worker. Stop other Codespace
Manager installations first: sites, templates, and components are cluster-scoped.
`KUBECONFIG` selects the API server, but image imports and device setup run on
the local worker. Run one suite at a time.

Complete the [development setup](../../DEVELOPMENT.md#set-up). Install Docker,
Git, kubectl, Helm, and GNU coreutils (`timeout`), and ensure `sudo` can run k3s.
Prepare the [runtime and StorageClass](../../charts/gitea-codespace/README.md#choose-a-workspace-runtime)
and check the [network prerequisites](../../charts/gitea-codespace/README.md#container-network-experiments).
The runner checks the isolation label on the selected RuntimeClass.

| Runtime | Worker preparation |
| --- | --- |
| Kata | Use a raw block StorageClass and [configure the Kata handler](../../charts/gitea-codespace/README.md#configure-the-kata-handler). CI uses the kernel shipped with Kata. |
| Sysbox | Install Sysbox and use a filesystem StorageClass. |
| Native | Use the default CRI runtime with CDI and a filesystem StorageClass. The runner uses `sudo` to load FUSE, check `/dev/fuse`, and register test devices with kubelet. |

The Internet access test opens a direct TCP connection to `1.1.1.1:443` from a
Runtime Pod. The fixtures also need access to their registries and package
sources. If downloads in the Docker persistence test require a proxy, export
`CODESPACE_E2E_HTTP_PROXY=http://proxy.example:3128`. This covers the test Pod
and its Docker-in-Docker daemon. The direct TCP check and the image mirror in
the workspace lifecycle test use their own network paths.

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

Set the kubeconfig and addresses. Use the worker's cluster-reachable IPv4
address; port `0` lets the fixture choose an available port:

```sh
export KUBECONFIG=/path/to/test-kubeconfig
export CODESPACE_E2E_NODE_ADDRESS="$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
export CODESPACE_E2E_GITEA_LISTEN="$CODESPACE_E2E_NODE_ADDRESS:0"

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

The suite exercises Manager failover, the two registries, network access,
Docker persistence, and the workspace lifecycle. See the [test design](https://github.com/ExplodingDragon/gitea-dev/blob/main/src/codespace/implementation.md#真实环境验证)
for the expected results across runtimes.

## Diagnostics and cleanup

The default artifact directory is `.tmp/e2e/<run-id>`. To override it, set
`CODESPACE_E2E_ARTIFACTS` to a new directory. The harness requires an unused
path because it deletes the directory after a successful run and cleanup.

If a test fails, start with the stage log in `diagnostics/`. The runner also
captures available Pod status, events, and current and previous container logs.
For a vanished Kata Pod, use the CI worker's kernel, Kata, and containerd logs
to distinguish a memory kill from a runtime exit or a failed assertion.

The runner removes the test release, test resources, and Native device fixtures.
Installed CRDs, imported images, and the worker's runtime and storage configuration
remain available for another run. After an interruption, check resources with
the `codespace.gitea.dev/e2e-run` label for that run ID. Identify the site's
namespace by its `codespace.gitea.dev/site-uid` label. For Native, also check the
test plugin processes and fixtures under `/var/run/codespace-e2e-devices` and
`/var/run/cdi/codespace-e2e-*.yaml` before retrying.
