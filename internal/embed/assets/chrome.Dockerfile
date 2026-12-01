# =============================================================================
# jailoc Chrome layer
#
# Optional Google Chrome for workspaces with desktop.chrome: google-chrome-stable
# at the exact version jailoc sets in JAILOC_CHROME_VERSION, installed from
# Google's apt repository, plus certutil (libnss3-tools) so that jailoc-guest
# can import the workspace CA bundle into Chrome's NSS database. The repository
# signing key is checked against Google's published primary key fingerprint
# before apt trusts it. Google keeps only current versions in its repository, so
# a version it has dropped fails the build with a hint to pick a newer one.
# Google's apt source is removed afterwards: the version is pinned and the layer
# gets no updates. A google-chrome wrapper in /usr/local/bin starts Chrome with
# the profile jailoc-guest uses, so a Chrome launched by hand and the one the
# guest supervises share their profile. jailoc adds this RUN fragment to the
# workspace layers Dockerfile, which runs as root, after the desktop steps,
# `ARG JAILOC_CLEAN_CACHES` and `ARG JAILOC_CHROME_VERSION`. The base image must
# be Debian or Ubuntu on amd64 or arm64, the architectures Google publishes.
# =============================================================================
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    set -eu; \
    if ! command -v apt-get >/dev/null; then \
      echo "jailoc: the Chrome layer needs a Debian or Ubuntu base image (apt-get not found); install Google Chrome in your own image instead" >&2; \
      exit 1; \
    fi; \
    arch=$(dpkg --print-architecture); \
    case "${arch}" in \
      amd64|arm64) ;; \
      *) echo "jailoc: Google publishes Chrome for amd64 and arm64 only, not ${arch}; use an amd64 or arm64 base image" >&2; exit 1 ;; \
    esac; \
    ver="${JAILOC_CHROME_VERSION}"; \
    pkgs=""; \
    command -v curl >/dev/null || pkgs="$pkgs curl"; \
    command -v gpg >/dev/null || pkgs="$pkgs gpg"; \
    dpkg-query -W -f='${Status}' ca-certificates 2>/dev/null | grep -q "install ok installed" || pkgs="$pkgs ca-certificates"; \
    if [ -n "$pkgs" ]; then \
      apt-get update; \
      DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends $pkgs; \
    fi; \
    tmp=$(mktemp -d); \
    trap 'rm -rf "$tmp"' EXIT; \
    chmod 0755 "$tmp"; \
    mkdir -m 0700 "$tmp/gnupg"; \
    curl -fsSL -o "$tmp/signing_key.pub" https://dl.google.com/linux/linux_signing_key.pub; \
    fpr=$(gpg --homedir "$tmp/gnupg" --batch --no-tty --show-keys --with-colons --fingerprint "$tmp/signing_key.pub" \
      | awk -F: '$1=="pub"{p=1;next} p&&$1=="fpr"{print $10;p=0}'); \
    if [ "$fpr" != "EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796" ]; then \
      echo "jailoc: the Google Linux signing key has primary key fingerprint '${fpr}', not EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796; refusing to trust it" >&2; \
      exit 1; \
    fi; \
    keyring=/usr/share/keyrings/google-chrome-jailoc.gpg; \
    gpg --homedir "$tmp/gnupg" --batch --no-tty --dearmor --output "$keyring" "$tmp/signing_key.pub"; \
    chmod 0644 "$keyring"; \
    printf '%s\n' 'repo_add_once="false"' 'repo_reenable_on_distupgrade="false"' > /etc/default/google-chrome; \
    echo "deb [arch=${arch} signed-by=${keyring}] https://dl.google.com/linux/chrome/deb/ stable main" > /etc/apt/sources.list.d/google-chrome-jailoc.list; \
    apt-get update; \
    if ! apt-cache madison google-chrome-stable | awk -F'|' -v want="${ver}-1" '{gsub(/[ \t]/,"",$2)} $2==want' | grep -q " ${arch} Packages"; then \
      echo "Chrome ${ver} is no longer in Google's repository (${arch}); set desktop.chrome_version to a current version or upgrade jailoc" >&2; \
      exit 1; \
    fi; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends -o Dpkg::Options::=--force-confold "google-chrome-stable=${ver}-1" libnss3-tools; \
    rm -f "$keyring" /etc/apt/sources.list.d/google-chrome* /etc/apt/trusted.gpg.d/google-chrome*; \
    printf '%s\n' '#!/bin/sh' 'exec /opt/google/chrome/google-chrome --user-data-dir=/home/agent/.local/share/jailoc/chrome --no-first-run --no-default-browser-check --password-store=basic "$@"' > /usr/local/bin/google-chrome; \
    chmod 0755 /usr/local/bin/google-chrome; \
    if [ -n "${JAILOC_CLEAN_CACHES:-}" ]; then apt-get clean && rm -rf /var/lib/apt/lists/*; fi
