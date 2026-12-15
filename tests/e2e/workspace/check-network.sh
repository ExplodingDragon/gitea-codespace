#!/bin/sh
# Copyright 2026 The Gitea Authors. All rights reserved.
# SPDX-License-Identifier: MIT

set -eu

# Each TAP reaches the other only through both bridges and the veth pair.
ns=codespace-e2e-net
sudo -n ip netns add "$ns"
trap 'sudo -n ip netns del "$ns"' EXIT
sudo -n ip netns exec "$ns" sh -euc '
ip tuntap add tun0 mode tun
ip link add test0 type veth peer name test1
for i in 0 1; do
  ip link add br$i type bridge
  ip tuntap add tap$i mode tap user "$SUDO_UID"
  ip link set test$i master br$i up
  ip link set tap$i master br$i up
  ip link set br$i up
done
exec runuser -u "$SUDO_USER" -- ./tap-probe
'
