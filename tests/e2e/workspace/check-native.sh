#!/bin/sh
# Copyright 2026 The Gitea Authors. All rights reserved.
# SPDX-License-Identifier: MIT

set -eu

test -c /dev/fuse
for allocation in "$CODESPACE_E2E_CDI" "$CODESPACE_E2E_CDI_NODE" "$E2E_MANUAL_ID"; do
  case "$allocation" in
  fuse0 | fuse1) ;;
  *)
    printf 'Invalid native allocation: %s\n' "$allocation" >&2
    exit 1
    ;;
  esac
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
case " $groups " in
*" $gid "*) ;;
*)
  printf 'Missing device group %s; actual groups: %s\n' "$gid" "$groups" >&2
  exit 1
  ;;
esac
printf device-write >"/dev/e2e-cdi/$CODESPACE_E2E_CDI_NODE"
printf device-write >/dev/e2e-manual/data
test "$(cat /opt/e2e-cdi/allocation)" = "$CODESPACE_E2E_CDI_NODE"
test "$(cat /opt/e2e-manual/allocation)" = "$E2E_MANUAL_ID"
test "$(cat /opt/e2e-node/proof)" = node-mount-proof

if [ "$1" = create ]; then
  printf '%s %s %s %s\n' "$CODESPACE_E2E_CDI" "$CODESPACE_E2E_CDI_NODE" "$E2E_MANUAL_ID" "$gid" >.codespace-native-device
else
  read -r previous_cdi previous_node previous_manual previous_gid <.codespace-native-device
  test "$previous_cdi" != "$CODESPACE_E2E_CDI"
  test "$previous_node" != "$CODESPACE_E2E_CDI_NODE"
  test "$previous_manual" != "$E2E_MANUAL_ID"
  case " $groups " in
  *" $previous_gid "*)
    printf 'Stale device group %s\n' "$previous_gid" >&2
    exit 1
    ;;
  esac
fi
