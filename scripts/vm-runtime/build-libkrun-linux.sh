#!/usr/bin/env bash
# Rebuild libkrun for Linux with the patches in libkrun-patches/.
#
# go-microvm's builder image ships libkrun at the release go-microvm pins.
# jailoc needs fixes that are merged upstream but not released yet:
#   0001  raise the x86_64 virtio IRQ range from 5-15 to 5-23 (libkrun
#         f5fc9f25). With 11 lines a workspace VM runs out of interrupts
#         after six shared directories; with 19 it fits typical workspaces.
#   0002  describe IOAPIC pins 16-23 in the MP table so the guest can route
#         the devices on them (not upstream: libkrun describes them only
#         through its opt-in ACPI tables).
#   0003  open inodes with O_NONBLOCK before unlinking on macOS so a FIFO
#         does not block the virtio-fs worker (upstream e3a887a2).
#   0004  bump imago to 0.2.6 so a discard or unmapping write-zeroes request
#         that reaches the end of a raw disk punches a hole instead of
#         truncating the image file (libkrun 1.19.8, 05898284; changes
#         only Cargo.toml and Cargo.lock).
#   0005  end the VMM worker thread once its channel is closed instead of
#         spinning on recv() errors (libkrun 1.19.8, e2ad81d1); needed by 0006.
#   0006  start the VMM worker thread on macOS without a GPU, so virtio-fs
#         DAX mappings get a reply instead of hanging the guest (libkrun
#         1.19.8, 7519abbc).
#   0007  back read-only virtio-fs DAX windows with a file opened O_RDWR
#         and map them into HVF without write access; HVF maps no shared
#         mapping of an O_RDONLY file, so the guest got EIO on its first
#         read fault in a DAX file (not upstream).
# Drop 0001 once go-microvm pins a libkrun release that contains it, and
# 0004-0006 once it pins 1.19.8 or later. The IRQ patches touch only x86_64
# code (on aarch64 they apply and change nothing); 0003, 0006 and 0007 touch
# only macOS code, which the Linux build ignores. 0004 adds crates that the
# builder image has not cached, so cargo downloads them during the build.
# The patches are applied to the source tree inside the builder image,
# which has the matching toolchain, and the result replaces libkrun.so.1.
#
# The image tag names only the libkrun release, so the versions of libkrun
# and libkrunfw are read from their source trees in the image, and libkrunfw
# with its license texts is copied from the same image. The image is pinned by
# digest (builder-image.sh), and its libkrun checkout must be at the commit
# pinned in libkrun-source.sh, the source the guest init is built from.
#
# The guest init libkrun embeds is the musl build from build-init.sh, so no
# glibc code ends up in libkrun.
#
# libkrun is built with cargo-auditable, which records the Rust crates it
# contains in a .dep-v0 section, so SBOM tools such as syft can list them.
#
# Usage: build-libkrun-linux.sh GO_MICROVM_CHECKOUT INIT OUT_DIR
#   GO_MICROVM_CHECKOUT  go-microvm checkout at the revision pinned in go.mod
#   INIT                 init.krun from build-init.sh
#   OUT_DIR              receives libkrun.so.1, libkrunfw.so.5, the libkrunfw
#                        LICENSE-* files and builder-versions.env
#
# Requires: Linux on x86_64 or aarch64, podman or docker.
set -euo pipefail

src=${1:?go-microvm checkout}
init=${2:?init.krun}
out=${3:?output directory}
here=$(cd "$(dirname "$0")" && pwd)
patches=$here/libkrun-patches
# shellcheck source=scripts/vm-runtime/builder-image.sh
. "$here/builder-image.sh"
# shellcheck source=scripts/vm-runtime/libkrun-source.sh
. "$here/libkrun-source.sh"

case "$(uname -s)/$(uname -m)" in
  Linux/x86_64 | Linux/aarch64) ;;
  *) echo "must run on Linux x86_64 or aarch64" >&2; exit 1 ;;
esac
mkdir -p "$out"
out=$(cd "$out" && pwd)
init=$(cd "$(dirname "$init")" && pwd)/$(basename "$init")
runtime=$(command -v podman >/dev/null 2>&1 && echo podman || echo docker)
image=$(builder_image "$src")
cargo_auditable=0.7.7

"$runtime" run --rm \
  -v "$patches:/patches:ro" -v "$init:/init/init.krun:ro" -v "$out:/out" \
  -e CARGO_AUDITABLE_VERSION="$cargo_auditable" -e LIBKRUN_COMMIT="$libkrun_commit" \
  "$image" \
  sh -euc '
    libkrun=$(git -C /opt/libkrun describe --tags --exact-match)
    head=$(git -C /opt/libkrun rev-parse HEAD)
    if [ "$head" != "$LIBKRUN_COMMIT" ]; then
      echo "builder image has libkrun $libkrun at $head, not the pinned $LIBKRUN_COMMIT" >&2
      exit 1
    fi
    libkrunfw=$(git -C /opt/libkrunfw describe --tags --exact-match)
    kernel=$(sed -n "s/^KERNEL_VERSION = //p" /opt/libkrunfw/Makefile)
    printf "LIBKRUN_VERSION=%s\nLIBKRUNFW_VERSION=%s\nKERNEL_VERSION=%s\n" \
      "$libkrun" "$libkrunfw" "$kernel" > /out/builder-versions.env
    cp /opt/libkrun-built/libkrunfw.so.5 /opt/libkrunfw/LICENSE-GPL-2.0-only \
      /opt/libkrunfw/LICENSE-LGPL-2.1-only /out/
    cd /opt/libkrun
    for p in /patches/*.patch; do
      echo "applying $(basename "$p")"
      patch -p1 --forward < "$p"
    done
    # The Makefile runs cargo build; a cargo in front of the real one on PATH
    # turns that into cargo auditable build.
    cargo install --locked --root /opt/auditable "cargo-auditable@$CARGO_AUDITABLE_VERSION"
    printf "#!/bin/sh\nexec %s auditable \"\$@\"\n" "$(command -v cargo)" > /opt/auditable/bin/cargo
    chmod +x /opt/auditable/bin/cargo
    PATH=/opt/auditable/bin:$PATH KRUN_INIT_BINARY_PATH=/init/init.krun make BLK=1 NET=1
    cp target/release/libkrun.so.1.* /out/libkrun.so.1
    readelf -S /out/libkrun.so.1 | grep -q "\.dep-v0" ||
      { echo "libkrun.so.1 has no cargo-auditable data" >&2; exit 1; }
  '
echo "patched libkrun: $out/libkrun.so.1"
