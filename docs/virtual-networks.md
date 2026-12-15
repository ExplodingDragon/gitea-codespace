# Virtual networks in a Dev Container

The primary Dev Container provides `/dev/net/tun` for both TUN (IP packets)
and TAP (Ethernet frames), including the primary service in a Compose project.
The examples use `sudo` and the `ip` command from `iproute2` in your image.

Compose sidecars and nested Docker containers use their own device and
capability settings. To create interfaces in a nested container, pass
`--device=/dev/net/tun --cap-add=NET_ADMIN` to `docker run`.

## Use a TAP interface

As the remote user, check device access first. Creating an interface requires
network administration privileges. Assign it to your UID so the application
can use it without running as root.

```sh
test -r /dev/net/tun && test -w /dev/net/tun && echo 'TUN/TAP device accessible'
sudo ip tuntap add dev tap-lab mode tap user "$(id -u)"
sudo ip link set dev tap-lab up
ip tuntap show dev tap-lab
```

Point your emulator or application at `tap-lab` in the same network namespace.
`NO-CARRIER` is normal until a program attaches. If opening `/dev/net/tun`
fails, check that your user has read and write access. If attaching fails,
check the owner shown by `ip tuntap show`.

After the application exits, remove the interface with
`sudo ip tuntap del dev tap-lab mode tap`. For a repeatable lab, use an
idempotent `postStartCommand` or a startup service to recreate the topology:
interfaces belong to the network namespace, which is recreated on resume.

## Run an isolated experiment

Use a separate namespace for test routes, bridges, or simulated packet loss so
changes do not interrupt the workspace connection. This example requires
NetEm in the kernel and `tc` and `ping` in your image. It adds 25 ms of delay
in each direction on an isolated loopback interface:

```sh
(
  set -e
  ns="lab-$$"
  sudo ip netns add "$ns"
  trap 'sudo ip netns del "$ns"' EXIT
  sudo ip -n "$ns" link set lo up
  sudo ip netns exec "$ns" tc qdisc add dev lo root netem delay 25ms
  sudo ip netns exec "$ns" ping -c 3 127.0.0.1
)
```

Expect a round-trip time of about 50 ms because both requests and replies
traverse the queue. For VLANs, virtual CAN buses, or standalone dummy interfaces,
check the [kernel requirements](../charts/gitea-codespace/README.md#container-network-experiments)
with your administrator.
