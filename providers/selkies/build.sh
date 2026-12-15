#!/bin/sh
# Copyright 2026 The Gitea Authors. All rights reserved.
# SPDX-License-Identifier: MIT

set -eu
. ./version.env
arch=${1:?architecture is required}
case $arch in
amd64)
  machine=x86_64
  checksum=$SELKIES_SHA256_AMD64
  ;;
arm64)
  machine=aarch64
  checksum=$SELKIES_SHA256_ARM64
  ;;
*)
  echo "Unsupported architecture: $arch" >&2
  exit 1
  ;;
esac

fetch() {
  curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --retry-all-errors -o "$1" "$2"
  printf '%s  %s\n' "$3" "$1" | sha256sum -c -
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
output=.tmp/$arch
asset=selkies-$SELKIES_VERSION-$machine.AppImage
fetch "$work/$asset" "https://github.com/selkies-project/selkies/releases/download/$SELKIES_VERSION/$asset" "$checksum"
# Extract on the native build runner so the Dev Container needs neither FUSE nor a writable bundle.
chmod +x "$work/$asset"
(cd "$work" && "./$asset" --appimage-extract >/dev/null)
"$work/squashfs-root/AppRun" --version | grep -F 'web client: embedded ('

# Ship the upstream sources, patches, and notices alongside the GPL-enabled release.
mkdir -p "$work/sources" "$work/licenses"
fetch "$work/sources/selkies.tar.gz" "https://codeload.github.com/selkies-project/selkies/tar.gz/refs/tags/$SELKIES_VERSION" "$SELKIES_SOURCE_SHA256"
fetch "$work/sources/x264.tar.gz" "https://codeload.github.com/mirror/x264/tar.gz/$X264_COMMIT" "$X264_SHA256"
fetch "$work/sources/x265.tar.gz" "https://bitbucket.org/multicoreware/x265_git/get/$X265_COMMIT.tar.gz" "$X265_SHA256"
tar -xOzf "$work/sources/selkies.tar.gz" "selkies-$SELKIES_VERSION/LICENSE" >"$work/licenses/Selkies-LICENSE"
tar -xOzf "$work/sources/selkies.tar.gz" "selkies-$SELKIES_VERSION/docs/licensing.md" >"$work/licenses/licensing.md"
tar -xOzf "$work/sources/x264.tar.gz" "x264-$X264_COMMIT/COPYING" >"$work/licenses/GPL-2.0"

rm -rf "$output"
mkdir -p "$output/bin" "$output/lib/egl_vendor.d"
mv "$work/squashfs-root" "$output/program"
mv "$work/licenses" "$work/sources" "$output/"
install -m 0555 runtime/prepare runtime/serve "$output/bin/"
install -m 0444 runtime/50_mesa.json "$output/lib/egl_vendor.d/"
printf '{"schemaVersion":1,"provider":"selkies","architecture":"%s","version":"%s"}\n' "$arch" "$SELKIES_VERSION" >"$output/manifest.json"
chmod -R a+rX "$output"
