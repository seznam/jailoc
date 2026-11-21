# =============================================================================
# jailoc desktop layer
#
# Optional desktop for workspaces with a desktop: Xvfb, the Openbox window
# manager, dbus, xterm and the small X tools jailoc-guest needs to start the
# session, plus the native Selkies web desktop (selkies-project/selkies), pinned
# to release 2.2.1 and installed from its .deb package for the base image's
# distribution and architecture after its SHA256 matched. No browser is
# installed here; the agent brings its own. jailoc appends this RUN fragment to
# a layer Dockerfile that runs as root, after `ARG JAILOC_CLEAN_CACHES`. The
# base image must be Debian 12 or 13, or Ubuntu 24.04 or 26.04, on amd64 or
# arm64: the distributions that Selkies publishes packages for.
# =============================================================================
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    if ! command -v apt-get >/dev/null; then \
      echo "jailoc: the desktop layer needs a Debian or Ubuntu base image (apt-get not found); install the desktop packages in your own image instead" >&2; \
      exit 1; \
    fi \
    && . /etc/os-release \
    && case "${ID}:${VERSION_ID}" in \
      debian:12) distro=debianbookworm ;; \
      debian:13) distro=debiantrixie ;; \
      ubuntu:24.04|ubuntu:26.04) distro=ubuntu${VERSION_ID} ;; \
      *) echo "jailoc: the desktop layer supports Debian 12 and 13 and Ubuntu 24.04 and 26.04 base images, not ${PRETTY_NAME:-${ID}:${VERSION_ID}}; install Selkies in your own image instead" >&2; exit 1 ;; \
    esac \
    && arch=$(dpkg --print-architecture) \
    && case "${distro}-${arch}" in \
      debianbookworm-amd64) sha=c4f3330e9774afd8975a812df4f701cd3cf5f58c7481dfbe12b4cbda49f3a753 ;; \
      debianbookworm-arm64) sha=dfa4517d5eef9ae10105360af58ca7d1c65a72c09e704554542a6e13013ab7e5 ;; \
      debiantrixie-amd64) sha=c59c3e5a528778d80f09daa552faae9b0c0cfae853c3ebbb380d8e6a850eb43d ;; \
      debiantrixie-arm64) sha=f5b422b470a05360e1f908b14f945c31f65c43e53bee43e4b0aceb887a334a0d ;; \
      ubuntu24.04-amd64) sha=4bc87969acf45951fbf6148b9d7e23717df58411e5a47d361b99b78842caaa8c ;; \
      ubuntu24.04-arm64) sha=dd9564100900cbbd2fe8cd7695c0a211a8c6abc32f2932c15dcfd631ac382dec ;; \
      ubuntu26.04-amd64) sha=69e0f7412c6b8eb34d1b1df916a3f870219595ad47600343077d44d6e0430490 ;; \
      ubuntu26.04-arm64) sha=58597d56ea399208b29f6e1ca4f643654582488b11b507aefbb56dce1b481091 ;; \
      *) echo "jailoc: the desktop layer has no Selkies package for architecture ${arch}; use an amd64 or arm64 base image" >&2; exit 1 ;; \
    esac \
    && pkgs="xvfb openbox dbus-x11 xterm fonts-dejavu-core x11-utils x11-xserver-utils xauth" \
    && if ! command -v curl >/dev/null; then pkgs="$pkgs curl"; fi \
    && if ! dpkg-query -W -f='${Status}' ca-certificates 2>/dev/null | grep -q "install ok installed"; then pkgs="$pkgs ca-certificates"; fi \
    && apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends $pkgs \
    && tmp=$(mktemp -d) \
    && trap 'rm -rf "$tmp"' EXIT \
    && chmod 0755 "$tmp" \
    && curl -fsSL -o "$tmp/selkies.deb" "https://github.com/selkies-project/selkies/releases/download/2.2.1/selkies-2.2.1-${distro}-${arch}.deb" \
    && echo "${sha}  $tmp/selkies.deb" | sha256sum -c - \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$tmp/selkies.deb" \
    && if [ -n "$JAILOC_CLEAN_CACHES" ]; then apt-get clean && rm -rf /var/lib/apt/lists/*; fi
