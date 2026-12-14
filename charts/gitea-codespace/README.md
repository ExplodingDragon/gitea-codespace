# Gitea Codespace Helm chart

This chart installs Codespace Manager and its administration service. Use the
administration page to connect Gitea and configure workspace environments,
Gateways, image mirrors, and build caches.

## Requirements

- Kubernetes 1.36 or later
- A CRI runtime supporting image volumes and their `subPath` mounts, such as
  containerd 2.2 or later
- Helm with OCI registry support
- kubectl and OpenSSL for the installation commands
- Gitea with Codespace support
- A compatible StorageClass
- A verified Kata or Sysbox RuntimeClass when using that runtime

Test the runtime and StorageClass together on every workspace node pool because
a successful Pod start does not verify nested containers or persistent storage.

## Choose a workspace runtime

| Runtime         | Isolation       | Workspace volume | Preparation                                                                                       |
| --------------- | --------------- | ---------------- | ------------------------------------------------------------------------------------------------- |
| Kata Containers | Virtual machine | Raw block PVC    | [Install Kata](https://github.com/kata-containers/kata-containers/blob/main/docs/installation.md) |
| Sysbox          | User namespace  | Filesystem PVC   | [Install Sysbox](https://github.com/nestybox/sysbox/blob/master/docs/user-guide/install-k8s.md)   |
| Native          | Node kernel     | Filesystem PVC   | Install the Device Plugins required by the environment                                            |

Review the [Sysbox limitations](https://github.com/nestybox/sysbox/blob/master/docs/user-guide/limitations.md)
before selecting it for environments that need devices or additional Linux
capabilities.

Label Kata and Sysbox RuntimeClasses so Manager can match them to an isolation
mode:

```sh
kubectl label runtimeclass kata-qemu-runtime-rs \
  codespace.gitea.dev/isolation=kata --overwrite
kubectl label runtimeclass sysbox-runc \
  codespace.gitea.dev/isolation=sysbox --overwrite
kubectl get runtimeclass -L codespace.gitea.dev/isolation
kubectl get storageclass
```

For QEMU-based Kata runtimes, enable direct I/O for the workspace block volume
in the runtime's `[hypervisor.qemu]` configuration:

```toml
block_device_cache_set = true
block_device_cache_direct = true
block_device_cache_noflush = false
```

Nested image builds already use the guest page cache. Direct I/O avoids a second
host block-device cache consuming the Pod's memory allowance during image
extraction or export. This reduces memory pressure; the guest and QEMU still
need adequate memory limits. Flush requests remain enabled for data durability.
Apply this to each selected Kata runtime, including
custom USB/IP variants, and use storage that supports direct I/O. Keep the
RuntimeClass's Pod overhead so Kubernetes accounts for the VM processes as well
as the workspace memory limit.

Native environments use the node's default CRI runtime. Install the required
Device Plugin and enable CDI when the device integration requires it. Confirm
that each extended resource appears in node allocatable capacity:

```sh
kubectl get nodes \
  -o custom-columns='NAME:.metadata.name,ALLOCATABLE:.status.allocatable'
```

Select the resource and its propagation settings in the environment template.
Suggested NVIDIA, Intel i915/xe, and AMD settings are editable starting points;
validate them against the installed plugin and Runtime image before publishing
the template. Filling suggestions preserves existing CDI or manual device
mappings. Kubernetes reserves the resource; the Agent prepares the devices
for the primary Dev Container on each create or resume.

| Setting | Source and behavior |
| --- | --- |
| CDI `selection: environment` | `deviceIDEnvironment` names a Runtime variable containing comma-separated IDs or fully qualified names for `kind`. NVIDIA envvar deployments can use `NVIDIA_VISIBLE_DEVICES` with `nvidia.com/gpu`. |
| CDI `selection: deviceNodes` | `deviceNodePaths` identifies Runtime device nodes, for example `/dev/dri/card*` with `intel.cdi.k8s.io/gpu`. Each visible identifying node must match one CDI device. Ambiguous aliases or shared control nodes require an allocation environment or manual mappings. |
| Manual devices | Map a Runtime device or directory to the Dev Container. Directories expand to their character and block devices. |
| Manual mounts | Choose `sourceScope: runtime` for paths already in the Runtime, or `node` for an explicit administrator-authorized hostPath. Node paths are staged separately so they do not replace Runtime system directories. |
| Forwarded environment | Read the named variables from the current Runtime Pod, including after resource reallocation. |
| Additional groups | Numeric GIDs grant device access to the main process and remote user commands. Use the actual device GIDs; group names and numbers can differ between images and nodes. Set `remoteUser` to an existing username or UID, because Docker exec omits supplementary groups when an explicit `user:group` is given. |

CDI definitions describe node-wide devices; selection identifies the current
Pod's allocation. A shared allocation can use fewer physical CDI devices than
the requested resource count. The Agent uses the device and mount paths already
exposed in the Runtime, so verify those paths and any required CDI hook
executables and dependencies in the Runtime image. Manual mappings use those
Runtime paths directly and can be configured independently of node CDI definitions.

Native Runtime Pods include `SYS_PTRACE` so Docker and Agent can access the
network namespace of a container whose main process is non-root. This applies
within the Runtime's private process namespace; Pod admission policies must
permit the required capabilities shown in the template editor.

### Container network experiments

Every primary Dev Container receives `/dev/net/tun` and `NET_ADMIN`, `NET_RAW`,
and `SYS_ADMIN`. These support TUN/TAP, virtual interfaces, routing experiments,
and named network namespaces. `SYS_ADMIN` permits the namespace bind mounts used
by `ip netns`; the outer Runtime Pod remains the isolation boundary. The remote
user stays unchanged and uses root or sudo for privileged operations. Development
images provide their own tools such as `iproute2`. Compose sidecars and further
nested Docker containers use their standard device and capability configuration.
The main container defaults to `apparmor=unconfined` because Docker's default
profile blocks namespace bind mounts. Explicitly configured security profiles
are preserved and must allow the intended network operations. This changes the
inner container profile, not the outer Runtime's security configuration.

Sysbox and Native nodes must provide `/dev/net/tun` as character device `10:200`;
the Pod mounts that one device. Enable the node's `tun`, `veth`, `bridge`, `dummy`,
`8021q`, and `sch_netem` support for the corresponding experiments. Kata uses its
guest kernel and guest TUN device. Check that the selected guest kernel provides
TUN/TAP, veth, bridge, and network namespaces. The supplied
[USB/IP kernel fragment](../../tests/e2e/kata-usbip.config) also includes dummy
interfaces, VLAN, netem, and virtual CAN. USB/IP is optional for ordinary
workspace operation. The Agent reports unavailable TUN support during startup
rather than starting a workspace with incomplete device access.

Native retains private Pod namespaces, scoped device allocation, and explicit
capabilities. Docker receives writable network sysctls under `/proc/sys/net`,
while other `/proc/sys` mounts remain read-only. This is best-effort protection:
Native still has broad node-kernel privileges for nested Docker and hardware
access. Use dedicated nodes when running untrusted Native workspaces. Kata and
Sysbox also rely on external CNI and node rules to protect other workloads from
network traffic; a firewall inside a compromised workspace is not that boundary.

### Verify

- Create a workspace for each isolation mode and StorageClass in use. Write a
  file, then stop and resume the workspace to check that its data persists.
- Run a nested container build in Kata and Sysbox environments.
- In Native environments, inspect the allocated devices and mounts, then access
  the device as the remote user through SSH, Web IDE, and a lifecycle command.
  Repeat after stop and resume to check access after reallocation.
- Publish a TCP port from a container with a non-root main process and connect
  through Gateway.
- In the main Dev Container, create a temporary namespace with `sudo ip netns add`,
  then create a TUN/TAP device and a veth pair inside it. Delete the namespace
  afterwards. Repeat after resume and with the intended systemd development image.

## Install

Store the administration token in a Secret so Helm values and release history
do not contain it.

```sh
kubectl create namespace codespace-system
kubectl -n codespace-system create secret generic codespace-admin \
  --from-literal=token="$(openssl rand -hex 32)"

helm upgrade --install codespace \
  oci://ghcr.io/explodingdragon/charts/gitea-codespace \
  --devel \
  --namespace codespace-system \
  --set admin.tokenSecret.name=codespace-admin \
  --wait \
  --timeout 5m
```

This installs the latest `main` prerelease. Published prerelease versions use
the form `0.1.0-main.<run>`; replace `--devel` with
`--version 0.1.0-main.<run>` when the installation must select one exact
chart. The source chart defaults to the `main` image tag with no digest for
local development, while each published chart contains the digest of the
platform image built for that chart.

## Configure event limits

`events.maxPerSecond` sets the maximum accepted workspace events per Codespace
in any one-second interval. It defaults to `5` and must be a positive integer.
Ordinary platform and build logs keep their existing limits.

Changing this value rolls the Manager deployment and applies to existing and
new Codespaces without rebuilding their Dev Containers. Each instance shares
one allowance across event types and callers, so launching more processes does
not increase its quota. Counters are in memory and reset on leader replacement.
See [Workspace events](../../docs/events.md) for the command and delivery limits.

## Configure Web IDE storage and image access

Web IDE programs are mounted read-only from the selected OCI image. Tags use
`pullPolicy: Always`; explicit digests use `IfNotPresent`. New or replacement
Pods resolve tags again, while running Pods retain their mounted content.
Nodes need space for pulled and unpacked images;
kubelet and the container runtime manage their cache and garbage collection.
Provider settings and installed extensions remain on the workspace volume so
they survive Pod replacement.

Configure `image.pullSecrets` when platform or provider images are stored in a
private registry. Manager uses these credentials to resolve provider metadata,
and the same credentials are available to workspace Pods. Registry connectivity
and certificate trust must work at both stages:

| Stage | Required access |
| --- | --- |
| Template configuration | Manager resolves the image and reads its metadata using the Manager process's network, proxy, and certificate trust. |
| Pod startup | The node's container runtime pulls and mounts the image using its own registry, proxy, and certificate configuration. |

Pull Secrets supply authentication, not CA trust or proxy configuration. The
site CA and Runtime trust bundle apply to Gitea connections and workspace
downloads; they do not configure Manager's provider registry client or the
node's container runtime. See the
[Web IDE provider guide](../../providers/README.md) for image selection and
editor configuration.

### Verify

- Resolve the provider image in an environment template, then create a
  workspace on each node pool to check image pulls and the read-only bundle mount.
- Open the editor as the Dev Container remote user, change a setting, and stop
  and resume the workspace to check that the setting persists.

## Connect Gitea

The administration Service is a ClusterIP by default. Access it from an
operator workstation with:

```sh
kubectl -n codespace-system port-forward \
  service/codespace-gitea-codespace-admin 18080:18080
```

Open <http://127.0.0.1:18080> and sign in with the administration token. Follow
the project [connection guide](../../README.md#connect-gitea) to create the
platform resources and register Gitea.

For a stable administration endpoint, configure `admin.ingress`. When Network
Policy is enabled, add the ingress controller networks to
`networkPolicy.adminIngressCIDRs`.

## Publish workspace access

Each Gateway has a same-name ClusterIP Service. Port `80` carries HTTP and
WebSocket traffic; port `22` carries SSH and SFTP. Publish HTTP with an Ingress
and SSH with a LoadBalancer Service, or route the ClusterIP Service through
existing cluster infrastructure. Configure public DNS and TLS at that boundary.
Configure Gateway trusted proxy CIDRs when a reverse proxy connects directly to
Gateway.

Workspace HTTP requests renew the browser session; active WebSocket and SSE
connections keep it valid, with the idle timeout starting when the last request
ends. Authenticated application ports retain a fixed session lifetime and their
own idle timeout; their traffic does not renew the Workspace session. Reopen an
expired application port session from the IDE's Ports view or its opening link
to reuse the workspace session. If the workspace session has also expired, the
opening link returns to Gitea for authentication. See
[Publish application ports](../../README.md#publish-application-ports) for the
CLI and browser workflow.

### Verify

- Open a workspace through the published HTTP address and use an IDE terminal
  to check WebSocket forwarding through the reverse proxy.
- Connect with SSH and SFTP using the configured public host and port.
- Open a private application port from the IDE, then open a public port's
  direct address in a browser without a Codespace session to check both access
  modes.

## Configure network access

Configure Runtime network access in **Gitea sites > Network access** before
creating workspaces. These rules also cover the nested Dev Container's traffic
through the Pod network. An imported USB network adapter uses a separate
physical network; see the [USB/IP network boundary](#enable-kata-usbip).
Internet access and communication between Codespaces in the same site are
separate switches, both disabled by default. Internet access allows outbound
TCP/UDP to public addresses; add internal CIDRs to exclude organization networks
that use public addresses. Explicit destinations grant a CIDR access through the
selected TCP/UDP protocols and individual ports, inclusive port ranges, or all
ports. These grants also apply when Internet access is disabled, so they can
authorize internal services and outbound proxies.

Allow the actual Gitea HTTP or SSH clone destination and the registries and
services needed by builds. A private Gitea address needs an explicit grant even
when Internet access is enabled. CIDR rules apply to destination IP addresses,
so account for the addresses a hostname resolves to. Successful Manager
registration verifies its control connection, not the Runtime's outbound path.

Gateway, Manager, both cache services, and cluster DNS retain their required connections.
The same-site switch permits bidirectional TCP/UDP between Runtime Pods,
including different users' Codespaces. Changes apply to existing and new Pods
through the cluster's NetworkPolicy controller. The network plugin must enforce
`endPort` for port ranges; existing connections may survive a policy update.
NetworkPolicy does not isolate a Pod from its resident node, and a permitted
proxy or image mirror makes its own upstream connections. Keep their access rules
appropriate for the services they expose.

### Verify

- A workspace can clone from its configured Gitea destination and reach the
  required build services through the selected direct or proxy path.
- TCP/UDP connections follow the configured CIDRs, protocols, and port ranges.
- Direct communication between the site's Runtime Pods follows the same-site
  switch, and Runtime Pods in other sites remain isolated.
- Gateway workspace access and required platform connections continue to work.

## Operations

### Component availability

Gateway, image mirrors, and build caches reconnect after a Manager leader change.
Existing traffic can continue while the current permit is valid, but requests
that need fresh authorization may temporarily return HTTP 503. If a component
stays unready, check the `codespace-manager` Lease in the management namespace,
then check the component logs for a disconnect followed by recovery, permit
expiry, or revocation.

If only one site shows `Unknown`, check connectivity and certificate trust
between Manager and that Gitea server. Manager retries the identity check before
accepting new work for the site.

### Certificate trust

Back up `Secret/<Helm fullname>-internal-ca` because running workspaces and
components trust this identity. Enable Kubernetes Secret encryption at rest.
Add a private Gitea CA to the site configuration when Gitea does not use a
publicly trusted certificate.

Each Runtime combines the system roots, the internal service root, the site
CA, and the optional proxy CA before starting its Docker daemon and build
clients. Git, registry token requests, HTTPS and OCI Feature downloads, and
`initializeCommand` use this trust set.

The Dev Container image must include its distribution's `ca-certificates`
bundle. Before starting or resuming the primary container, Agent adds platform
certificates to that container's own system bundle, preserving the image's
public and enterprise roots. Each controlled start or resume combines the current
site CA with the proxy CA saved in the instance's configuration snapshot;
editing a template's proxy CA affects subsequently created instances.
Shells, IDEs, and systemd services use the prepared trust from their first process
start. Compose companion services retain their own trust configuration.
Dockerfile `RUN` commands and Feature installation scripts
execute inside the build image and use that image's own certificate configuration.
Component mTLS identities remain in separate Secrets and are not exposed to
the Dev Container.

#### Verify

- Create a workspace using the site's private CA and check repository cloning,
  image builds, and HTTPS or OCI Feature downloads.
- Check HTTPS access to the required public and enterprise services from the
  primary container, then repeat after stop and resume to verify its trust bundle.

### Image mirrors

In **Components**, create an **Image mirror** for public OCI images and Dev
Container Features. Add at least one upstream registry and its allowed
repositories. An exact name such as `library/debian` selects one repository;
`devcontainers/*` matches a prefix. Workspaces have read-only access. The mirror
contacts the upstream without forwarding workspace credentials, so configure
its outbound proxy and allowed repositories accordingly.

In the site settings, select **Image mirrors** in priority order. Manager picks
the first available mirror when creating a workspace. Include the same required
upstreams on each fallback mirror: the list selects one service, not a chain of
per-registry rules. If the mirror is unavailable or a pull fails, the Runtime
uses the original registry, subject to the site's network policy, authentication
and certificate trust. Dockerfile references such as `FROM` are resolved by
BuildKit separately.

### Remote build cache

Create a **Build cache** and select it under **Build caches** on the site.
Manager chooses the first available service in this list independently of the
image mirror. Both lists are optional; a site with just a Gateway can build
locally and pull directly from upstream registries.

Enable **Remote build cache** on the environment template
(`runtime.devContainer.buildCache`). It is off by default and is saved in each
new instance's configuration snapshot. Turning it off leaves image pulls through
the site's mirror available.

Build caches are private to a site UID and user ID. Within that scope, identical
Feature build inputs reuse the completed image across repositories. BuildKit
cache references remain separate by repository and build configuration so one
repository's export preserves another's cache. Enable sharing for trusted
repository code: templates that permit caching grant access to that user's
cache, including private build outputs. The repository flag controls automatic
cache use; these access permissions come from the template.

See [Build caching](../../docs/build-cache.md) for repository settings and build
credential handling. Stop and resume use local data retained in each instance's
PVC. Disabling caching affects new cache use; existing remote data is reclaimed
through the maintenance policy below.

### Cache maintenance

Each mirror or build cache runs one registry inside the cluster using Manager's
internal CA. Budget resources, storage and retention separately for each
component. Use a PVC for filesystem storage or an S3 bucket with an appropriate
prefix. To change the storage driver or an existing PVC's StorageClass, create a
replacement and update the site's selection. The component's role and driver are
fixed at creation so an edit cannot silently replace its storage.

To expand a PVC, first check that the StorageClass supports expansion. To
reduce disk usage, lower the maximum cache size; the PVC keeps its allocated
capacity.

The maximum size is a soft limit on the component's committed blobs, checked
during cleanup. Retention age is measured from repository updates, not reads.
The filesystem reserve also accounts for temporary uploads. Under disk pressure,
the mirror serves only locally cached digests. For a tag or a miss, the Runtime
retries the original registry.

Maintenance pauses new use of the affected component while existing credentials
expire. New workspaces use the next available candidate of that role or proceed
without that acceleration. Direct mirror pulls and Feature image transfers time
out after two minutes without progress. A failed cache export preserves the local
build result.

Disable a component to stop new grants and scale its Deployment to zero while
keeping its credentials and storage. Re-enable it to reuse the data. To delete
it, remove all site references, disable it and wait for its writer lease to
expire (up to 30 seconds from the last renewal). **Deleting a filesystem cache
also deletes its PVC.** The StorageClass reclaim policy determines what happens
to the backing volume. For S3, manage retained objects under the component's
prefix in the bucket.

For an enabled but unavailable component, check its Deployment, the last
heartbeat and the `cache-owner-<component-name>` Lease. A stopped writer's last
usage report can remain visible after its lease expires. Verify that the Runtime
Pod can reach the selected Service on `443/https`.

## Enable Kata USB/IP

USB/IP is discovered from the running Kata guest rather than configured on an
environment template. This keeps the template tied to its isolation boundary:
an ordinary Kata kernel starts normally, while a kernel with an active VHCI
controller also exposes the USB/IP workflow.

Build or select a Kata guest kernel with `CONFIG_DEVTMPFS`, `CONFIG_USB`,
`CONFIG_USBIP_CORE`, `CONFIG_USBIP_VHCI_HCD`, and the drivers for the intended
devices. For example, CDC ACM serial devices require `CONFIG_USB_ACM`. Building
these options into the kernel makes them available without maintaining a guest
module installation. When either USB/IP option is a module, load it during guest
startup so `/sys/devices/platform/vhci_hcd.*` exists before the Runtime Agent
starts. The platform image supplies the `usbip` client, `lsusb`, and the USB
vendor/product database; the guest root filesystem supplies the kernel's
startup environment.

The supplied [kernel configuration](../../tests/e2e/kata-usbip.config) also
includes these device drivers:

| Devices | Guest support |
| --- | --- |
| USB disks | SCSI disk, USB Storage/UAS, MBR/GPT, ext4, FAT, exFAT, NTFS3 |
| Serial adapters | CDC ACM, FTDI, CP210x, CH341, PL2303 |
| HID debug probes | USB HID, generic HID, HIDRAW |
| I2C/GPIO bridges | CP2112, MCP2221, MCP2200 with their supported interfaces |
| SPI bridges | CH341 controller and spidev; child device binding depends on the hardware |
| Test instruments | USBTMC |
| USB Ethernet and development-board networking | CDC Ethernet/NCM, RNDIS, ASIX, AX88179/178A, RTL8152/8153 |
| USB-CAN | SocketCAN RAW, GS USB/candleLight, PEAK USB; virtual CAN for local tests |

The Agent delivers VHCI network interfaces to the primary Dev Container,
including after a container restart. It identifies their USB device paths rather
than interface names, preserving the management interface. Users configure
addresses and routes inside the container; see
[Use an attached device](../../docs/usbip.md#use-an-attached-device) for interface
names, device-change logs, and application permissions.

Use the [kernel build guide](../../tests/e2e/README.md#prepare-kata-usbip-tests)
to produce and validate the kernel for the selected Kata runtime.

After starting a Kata Codespace, verify the Runtime Pod before publishing the
workflow to users:

```sh
kubectl exec -n '<site-namespace>' '<runtime-pod>' -c runtime -- \
  sh -c 'test -d /sys/devices/platform/vhci_hcd.0 && command -v usbip'
```

The primary Dev Container sees the guest's device nodes under `/dev`. To manage
hotplug permissions, use an image that runs udev or eudev with suitable device
rules and user groups.
The platform allows raw USB, USB serial, CDC ACM, I2C, SPI, USB miscellaneous
devices (including USBTMC), and the guest's registered HIDRAW and GPIO character
device classes. HIDRAW and GPIO major numbers are discovered at container
creation because the kernel allocates them dynamically. Load those drivers
before creating the Dev Container; the supplied configuration builds them in.
Existing containers retain their creation-time device rules. The default
`NET_ADMIN` capability also supports eudev's netlink events, and `SYS_ADMIN`
allows filesystem mounting. Block-device access still needs the appropriate
device permissions. Verify kernel support, device rules, and userspace
permissions together.

The isolation boundary is the Kata virtual machine assigned to one Codespace;
processes in that workspace share its attached hardware. Configure the Kata
handler with `privileged_without_host_devices=true` so privileged workloads
receive guest capabilities without implicitly receiving Kubernetes node
devices. Review explicit `privileged`, `devices`, `capAdd`, and network-sharing
settings in development configurations because they can broaden access within
the guest. The default USB device-class rules are not per-device restrictions.
See the [Kata USB design](https://github.com/ExplodingDragon/gitea-dev/blob/main/src/codespace/runtime-platform.md#kata-usb-%E8%AE%BE%E5%A4%87)
for the mount and forwarding implementation.

SSH authenticates the connection; the device server and guest drivers still
need their own security review. Protect the workstation's USB/IP endpoint from
unintended clients.

A USB Ethernet adapter can reach the network connected to its physical port
without passing through the Kubernetes CNI. Connect imported adapters only to
an isolated lab network, or enforce access using external network equipment.
Container network namespaces determine interface ownership; they do not prevent
a compromised workspace from reaching other devices on that physical network.

Stop hooks should tolerate a device already being offline, because the Gateway
can revoke access before the hook runs.

### Verify

Before production use, follow the [USB connection guide](../../docs/usbip.md)
with disposable hardware representative of the intended devices:

- List, attach, use, and detach a disposable device as the configured non-root
  user. Check the resulting device nodes and udev permissions; a storage test
  also needs explicitly granted block-device access and a privileged mount
  command, for example through sudo.
- Stop and resume the workspace, reconnect the USB source, and repeat the
  device operation while checking ordinary terminal and network access.
- If using several device servers, connect two named sources and confirm that
  closing one leaves the other's devices usable.
- Attach a network adapter and inspect `ip link` inside the main Dev Container.
  Verify addresses, routes, reconnect, and restart on an isolated lab network,
  while checking that SSH and Web IDE management access remains available.

## Resource monitoring

Manager prefers the cluster Metrics API for Runtime CPU and memory usage,
with Agent cgroup measurements as a fallback. Install Metrics Server if the
cluster does not already provide `metrics.k8s.io`. Limits come from the actual
Runtime Pod configuration; an unset limit is displayed as unlimited.

Filesystem usage combines Runtime observations with kubelet volume statistics
when the cluster exposes them. Kata block volumes use the mounted filesystem
observation. The displayed total is the observed filesystem capacity; usage is
that capacity minus the smallest available-space observation. This includes
space reserved by the filesystem rather than only workspace file sizes. The
PVC request is not a measurement of free space, and shared filesystem capacity
is not an exclusive workspace quota.

The chart grants `list` on `metrics.k8s.io/pods` for CPU and memory statistics
and `get` on `nodes/proxy` for kubelet filesystem statistics. Kubernetes grants
the latter permission for the complete node proxy. Operators managing RBAC
separately can omit it and use Runtime filesystem observations instead. Missing
monitoring APIs or permissions affect displayed statistics, not workspace
lifecycle.

### Verify

- Compare CPU and memory usage with the Runtime container in `kubectl top pod
  --containers`, allowing for different sample times.
- Compare the displayed filesystem capacity and available space with the
  mounted workspace filesystem, accounting for any shared storage.

## Upgrade

If a site uses a single `cache` component for both roles, record its settings
and detach it from all sites before applying the new CRDs. Disable it and wait
for the writer to stop before deleting it. After upgrading, configure image
mirrors and build caches separately. Cache data is repopulated on demand;
workspace PVCs are independent.

Helm does not upgrade CRDs placed in the chart's `crds` directory. Apply the
CRDs from the target chart version before upgrading Manager so the API server
accepts the new resource shape:

```sh
CHART=oci://ghcr.io/explodingdragon/charts/gitea-codespace
VERSION='<chart-version>'

helm show crds "$CHART" --version "$VERSION" |
  kubectl apply --server-side --force-conflicts \
    --field-manager=gitea-codespace-crds -f -

helm upgrade --install codespace "$CHART" \
  --version "$VERSION" \
  --namespace codespace-system \
  --set admin.tokenSecret.name=codespace-admin \
  --wait
```

Using the same version keeps CRDs, Manager, and the platform image aligned.
`--force-conflicts` is required when an earlier Helm release owns the CRD version
field; it transfers that field to the dedicated CRD manager used by this command.

## Chart values

[`values.yaml`](values.yaml) lists the defaults and
[`values.schema.json`](values.schema.json) defines the accepted values. Use a
values file for installation-specific settings so upgrades remain repeatable.
