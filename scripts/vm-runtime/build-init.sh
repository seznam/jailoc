#!/usr/bin/env bash
# Build libkrun's guest init (init.krun) against musl libc.
#
# libkrun embeds a static init binary that runs as PID 1 in the guest. Its own
# build compiles it against the build host's glibc, which would put LGPL code
# into libkrun. jailoc builds it from the same libkrun source in a pinned
# Alpine image instead, statically linked against musl (MIT), and hands it to
# the libkrun build through KRUN_INIT_BINARY_PATH. The compiler flags match
# libkrun's src/init_blob/build.rs. libkrun is cloned at the commit pinned in
# libkrun-source.sh.
#
# Usage: build-init.sh GO_MICROVM_CHECKOUT OUT_DIR
#   GO_MICROVM_CHECKOUT  go-microvm checkout at the revision pinned in go.mod
#   OUT_DIR              receives init.krun and init.env (libkrun, musl and
#                        GCC versions)
#
# Requires: Linux on x86_64 or aarch64, or macOS on arm64 (for a local
# darwin/arm64 runtime build), git, podman or docker. The init is built for
# the host architecture; on macOS in the container runtime's arm64 Linux VM.
set -euo pipefail

src=${1:?go-microvm checkout}
out=${2:?output directory}
here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=scripts/vm-runtime/libkrun-source.sh
. "$here/libkrun-source.sh"
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64) arch=amd64 ;;
  Linux/aarch64 | Darwin/arm64) arch=arm64 ;;
  *) echo "must run on Linux x86_64 or aarch64, or macOS arm64" >&2; exit 1 ;;
esac
alpine=docker.io/library/alpine:3.24.3@sha256:be2656061b536c1883c4034790e21d0a09c5aaaf51968b89368a3c0371ea2c9a
libkrun=$(libkrun_release "$src")
mkdir -p "$out"
out=$(cd "$out" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
runtime=$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)

clone_libkrun "$src" "$work/libkrun"
"$runtime" run --rm --platform "linux/$arch" \
  -v "$work/libkrun/src/init_blob/init:/src:ro" -v "$out:/out" \
  -e LIBKRUN_VERSION="$libkrun" -e ARCH="$arch" \
  "$alpine" \
  sh -euc '
    apk add --no-cache gcc musl-dev linux-headers binutils >/dev/null
    cc -O2 -static -Wall -o /out/init.krun /src/init.c /src/dhcp.c
    if readelf -l /out/init.krun | grep -q INTERP; then
      echo "init.krun is not static" >&2
      exit 1
    fi
    musl=$(ldd --version 2>&1 | sed -n "s/^Version //p")
    printf "LIBKRUN_VERSION=%s\nARCH=%s\nMUSL_VERSION=%s\nGCC_VERSION=%s\n" \
      "$LIBKRUN_VERSION" "$ARCH" "$musl" "$(cc -dumpversion)" > /out/init.env
  '
cat "$out/init.env"
