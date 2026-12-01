# Image Resolution Reference

During `jailoc up` and `jailoc restart`, jailoc resolves the workspace image with a Docker daemon, then converts its layers into read-only EROFS images in the VM image cache, which the workspace VM mounts as its root file system.

---

## Build location

| `[vm] builder` | `isolated_build` | Docker daemon used |
|---|---|---|
| any | `true` | Builder VM of the workspace (`~/.cache/jailoc-vm/workspaces/<workspace>/builder`), with its own build cache and the workspace's network policy |
| `"auto"` or empty | `false` | Host daemon when it answers, is Docker Engine 25 or later, and runs Linux on the host's CPU architecture, otherwise the shared builder VM |
| `"docker"` | `false` | Host daemon; `jailoc up` fails when it is unusable |
| `"vm"` | `false` | Shared builder VM (`~/.cache/jailoc-vm/builder`) |

With an external [`ca_bundle`](configuration.md#image-builds-with-a-ca-bundle) selected, the host daemon is never used: `"auto"` with `isolated_build = false` builds in the shared builder VM, `isolated_build = true` keeps the workspace's builder VM, and `"docker"` is rejected before the build starts, also with `isolated_build = true`. A builder VM that can't start fails the build, with no fallback to the host daemon. With `ca_bundle = false`, or when automatic discovery selects no file, the table applies unchanged.

`jailoc down --purge` deletes the workspace's builder VM and its build cache.

The data disk of the shared builder VM is sized by [`[vm] builder_disk`](configuration.md#vm) (default `20g`). The data disk of an `isolated_build` builder VM is sized by the workspace's `docker_disk`.

- jailoc builds with BuildKit when the daemon reports it as its default builder, and with the classic builder otherwise. A build with a forwarded `ca_bundle` requires BuildKit and the standard Dockerfile frontend, and fails with an error on a classic builder or a custom frontend.
- With BuildKit, the embedded Dockerfile, the agent layer and the Docker layer keep apt and npm downloads in BuildKit cache mounts, which survive image pruning.
- The classic builder gets the same Dockerfiles without the cache mounts.
- Preset and overlay Dockerfiles are built as written.

---

## Resolution Cascade

The first step that applies wins; later steps are skipped.

| Step | Trigger | Result |
|------|---------|--------|
| [1](#step-1-workspace-image) | `image` in `[workspaces.<name>]` | Used as is |
| [2](#step-2-defaults-image-with-workspace-overlay) | `[defaults] image` and workspace `dockerfile` | Built: `jailoc-<workspace>:<content-hash>` |
| [3](#step-3-defaults-image) | `[defaults] image`, no workspace `dockerfile` | Used as is |
| [4](#step-4-base-dockerfile) | `[base] dockerfile`, no workspace or default `image` | Built: `jailoc-base:preset-<content-hash>` |
| [5](#step-5-embedded-dockerfile) | none of the above | Built: `jailoc-base:embedded` |

Steps 2, 4 and 5 add the Docker layer, desktop layer, agent layer and workspace overlay below; their tags are in [Image Tag Summary](#image-tag-summary).

![Image resolution cascade: 1, a workspace image is used as is; 2, defaults.image with a workspace Dockerfile is built into jailoc-<workspace>:<hash> with the Docker layer, agent layer and workspace Dockerfile; 3, defaults.image is used as is; 4, base.dockerfile is built into jailoc-base:preset-<hash> with the Docker and agent layers; 5, otherwise jailoc-base:embedded is built with the Docker and agent layers. Every result is pulled if missing, exported with docker save and converted into EROFS layer images in the VM image cache.](img/image-resolution.svg)

### Step 1: Workspace image

**Trigger:** `image` is set in `[workspaces.<name>]`.

- No build runs.
- `dockerfile` and `build_context` are not consulted; combining them with `image` is a validation error.

### Step 2: Defaults image with workspace overlay

**Trigger:** `[defaults] image` and workspace `dockerfile` are both set.

- The [Docker layer](#docker-layer-steps-2-4-and-5), the [desktop layer](#desktop-layer-steps-2-4-and-5) and the [agent layer](#agent-layer-steps-2-4-and-5) are built on top of `defaults.image`, then the workspace Dockerfile on top of that, passed as the `BASE` build argument.
- Build failure is fatal.

The workspace Dockerfile must start with:

```dockerfile
ARG BASE
FROM ${BASE}
```

### Step 3: Defaults image

**Trigger:** `[defaults] image` is set and the workspace has no `dockerfile`.

No build runs.

### Step 4: Base Dockerfile

**Trigger:** `[base] dockerfile` is set and no workspace or default `image` is set.

- The Dockerfile is loaded from a local path or HTTP(S) URL (maximum 1 MiB) and built.
- Load or build failure is fatal; there is no fallback to the embedded image.

### Step 5: Embedded Dockerfile

**Trigger:** none of the above apply.

- The Dockerfile embedded in the jailoc binary is built as `jailoc-base:embedded`, unless that image was already built from the same Dockerfile and build arguments.
- A changed embedded Dockerfile or changed build arguments rebuild the image automatically.
- Updates of the mutable `ubuntu:26.04` tag reach the image only after `docker rmi jailoc-base:embedded`.
- A running VM adopts a rebuilt image only after `jailoc restart`; `jailoc up` on a running VM reloads it without changing its image.
- See [Default Image](default-image.md).

### Docker layer (steps 2, 4 and 5)

Added when `enable_docker` is on:

- Docker CE, the buildx and compose plugins and `nftables` are added in a layer on top of the base image, tagged `jailoc-docker:<content-hash>`.
- The binaries are pinned and checksum-verified in the embedded `docker.Dockerfile` and copied to `/usr/local/bin` and `/usr/local/lib/docker/cli-plugins`.
- `nftables` is installed with `apt-get` unless `nft` is on `PATH`.

Skipped when `enable_docker = false` or `protect_git = true`. Images used directly (steps 1 and 3) get no Docker layer and must contain `dockerd` for Docker in the VM.

### Desktop layer (steps 2, 4 and 5)

Added when `enable_desktop` is on:

- The stock `apt` packages `xvfb`, `openbox`, `dbus-x11`, `xterm`, `fonts-dejavu-core`, `x11-utils`, `x11-xserver-utils` and `xauth`, and the upstream Selkies 2.2.1 package with its bundled web client, are installed as root in a layer on top of the Docker layer (or the base image when it is skipped). The layer is tagged `jailoc-desktop:<content-hash>`, and its hash also covers the base image ID.
- The Selkies package is downloaded from the upstream GitHub release for the base image's distribution and architecture and verified against a pinned SHA-256 checksum before it is installed. The supported bases are Ubuntu 24.04 and 26.04 and Debian bookworm and trixie, each on `amd64` and `arm64`.
- The layer adapts the bundled text clipboard codec to run without browser workers. An explicit image needs a worker-free client for clipboard sync through the proxy.
- The base image must be Debian or Ubuntu based; the build fails when `apt-get` is missing.
- No browser is installed.

Skipped when `enable_desktop = false`. Images used directly (steps 1 and 3) get no desktop layer. Before the VM boots, `jailoc up` looks in the image on the host for `Xvfb`, `openbox`, `dbus-run-session`, `xterm` and `selkies`, and fails naming the missing ones. Such an image must contain them, as it must contain `dockerd` for Docker in the VM: the packages `xvfb`, `openbox`, `dbus-x11` and `xterm`, and Selkies 2.2.1 with its bundled web client. The check doesn't look for the web client itself, which the guest's readiness check covers. See [Default Image](default-image.md#desktop-layer).

### Agent layer (steps 2, 4 and 5)

- The workspace's [coding agent](configuration.md#coding-agents) is installed with `npm install -g` of its pinned package (Antigravity CLI: its checksum-verified GitHub release binary).
- The layer sits on top of the desktop layer, or the Docker layer, or the base image, whichever is the topmost that applies, and is tagged `jailoc-agent-<agent>:<content-hash>`.
- The base image needs `npm` on `PATH` (Antigravity CLI: `curl`, `tar` and `sha256sum`).

Skipped with `agents.<agent>.install = false`. Images used directly (steps 1 and 3) get no agent layer and must contain the agent binary.

### Workspace overlay (steps 4 and 5)

After step 4 or 5, a workspace `dockerfile` is built on top of the agent layer (or the base image when it is skipped) with `BASE` set to it.

---

## Build details

- `<content-hash>` is derived from the SHA-256 of the Dockerfile content: 8 hex characters for workspace overlays, 16 for `[base] dockerfile` presets.
- The Docker, desktop and agent layer hashes also cover the base image ID, and a layer whose tag already exists is not built again.
- Host proxy variables (`HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`, `FTP_PROXY`, `ALL_PROXY` and lowercase variants) are passed as build arguments to every build.
- With an external `ca_bundle` selected, every image jailoc builds (base, Docker, desktop and agent layers, workspace overlay) gets the bundle's trust. See [Image builds with a CA bundle](configuration.md#image-builds-with-a-ca-bundle) for stage requirements and exceptions. Images used as is (steps 1 and 3) are not built. The bundle's digest is part of the tags of the images jailoc builds, of jailoc's build decisions and of the build's cache keys, so a changed bundle, including one edited in place, or `ca_bundle = false` rebuilds the affected images.
- Overlay build context: `build_context` when set; otherwise the Dockerfile's parent directory for a local path, or an empty temporary directory for a URL.
- Images from steps 1 and 3 are pulled for `linux/<host architecture>` when the daemon does not have them.

## Converting for the VM

jailoc exports the final image with `docker save` and converts each layer it does not have yet into one read-only EROFS image file.

### Cache layout

| Item | Location or content |
|------|---------------------|
| Layer image | `~/.cache/jailoc-vm/images/erofs/layers/<DiffID>.erofs`, one file per layer |
| Workspace image | Directory `~/.cache/jailoc-vm/images/erofs/images/<image ID>/` (reference `jailoc.local/erofs:<image ID>`) |
| Image directory content | Hard links `000.erofs`, `001.erofs`, … to the image's layers, bottom layer first, and an `image.json` with the layer order and the image's `ENV` |

- No host directory tree is extracted.
- An image ID already in the cache is not converted again.
- Layers shared by images are stored once.
- A rebuild that changes only the top layer converts only that layer.

### Preserved metadata

The layer images keep these on Linux and macOS hosts alike:

- The image's own numeric owners.
- Modes (setuid, setgid, sticky).
- Extended attributes (including file capabilities).
- Hard links and device nodes.

File names stay case-sensitive on case-insensitive macOS volumes.

### Whiteouts, opaque directories and placeholders

- OCI whiteouts become overlayfs whiteouts (0/0 character devices) and opaque directories (`trusted.overlay.opaque`), so deletions in upper layers hide lower content as in Docker.
- overlayfs ignores an opaque mark on a layer's root. When a layer's root is opaque, the image directory starts with that layer and leaves out the layers below it.
- A layer can add entries to a directory without an entry for the directory itself. The layer image then has a placeholder directory, owned by root with mode 0755, that would cover the lower layer's directory. jailoc marks such placeholders, and for an image that has them it adds one more file to the image directory: a layer of only directories, mounted above the others, that gives each such directory its owner, mode, time stamp and extended attributes from the layers below.

### Entries left out or rewritten

- AUFS hard link targets (`.wh..wh.plnk`) and other AUFS metadata entries are left out, as in Docker; hard links to the targets keep their data.
- PAX global headers are skipped.
- Old GNU sparse files are stored with their holes filled in.

### Import limits

An import converts at most:

- 30 GiB of file data, counting sparse files at their full size.
- One million entries per layer.

Larger images fail to import.

### Cache pruning

After every import, jailoc removes:

- Workspace image directories of its own cache (under the current home directory) that no workspace uses any more and that are older than one hour.
- Layer files that no remaining image links to.

The builder VM image stays in go-microvm's directory image cache; only workspace VMs use EROFS images.

### Progress output and size warning

- `jailoc up` prints `Converting image <name> for the workspace VM...`, `Converting image layers (n/m)…` and `Linking image layers…` while it works.
- Before it converts an image, it warns when the workspace Dockerfile adds more than 20 layers or more than 5 GiB, as Docker reports the sizes, since the conversion takes a while and each layer slows down file lookups in the VM. Fewer `RUN` steps or a multi-stage build help.
- The base image and the Docker, desktop and agent layers jailoc adds do not count. An image used as is (`image`, or `defaults.image` without a workspace `dockerfile`) counts in full.

### Docker Engine requirement

`docker save` must write an OCI image layout, which requires Docker Engine 25 or later. With an older host daemon, `"auto"` builds in the shared builder VM and `"docker"` fails.

### Image labels and unused images

- jailoc labels the images it builds with `com.github.seznam.jailoc`.
- It never prunes the host Docker daemon, because a daemon can be shared with other users and other jailoc home directories. Unused images stay until their owner removes them.
- List them with `docker images --filter label=com.github.seznam.jailoc` and remove chosen ones with `docker image rm <image>`.

### Builder cache maintenance

jailoc maintains the cache of the builder VMs it owns, the shared builder VM and the `isolated_build` builder VMs, and only those.

- Maintenance runs under the builder's exclusive lock, before and after each build (also after a failed one), so it never overlaps a build on that builder. A maintenance failure only warns; it doesn't fail the build.
- Inside the builder VM, Docker 29 garbage collection works best effort towards a build cache of at most 50% of the disk with at least 20% of the disk free. The explicit prune through the Docker SDK uses the same targets, before and after the build. They are targets, not a hard quota.
- Only images that jailoc built (selected by the `com.github.seznam.jailoc` label) are removal candidates, and they are removed without force. These are kept:
    - images whose ID is converted into the VM image cache,
    - the base and agent ancestors of a kept image,
    - images created less than one hour ago,
    - images used by a container,
    - images with a foreign tag, one outside the `jailoc-*` repositories.
- The active build cache, the layers of the images being built and a single large build can exceed the targets.

A builder disk that is already full can't be pruned, because the Docker daemon can't run. See [Builder VM disk is full](../how-to/troubleshooting.md#builder-vm-disk-is-full).

### Ignored image settings

The image's `ENTRYPOINT`, `CMD`, `USER`, `WORKDIR` and `EXPOSE` are not used; see [Overlay Compatibility](overlay-compatibility.md).

---

## Image Tag Summary

| Source | Tag |
|--------|-----|
| Workspace `image` | unchanged |
| `defaults.image` with workspace overlay | `jailoc-<workspace>:<content-hash>` |
| `defaults.image` | unchanged |
| `[base] dockerfile` | `jailoc-base:preset-<content-hash>` |
| Embedded Dockerfile | `jailoc-base:embedded` |
| Docker layer on step 2, 4 or 5 | `jailoc-docker:<content-hash>` |
| Desktop layer on step 2, 4 or 5 | `jailoc-desktop:<content-hash>` |
| Agent layer on step 2, 4 or 5 | `jailoc-agent-<agent>:<content-hash>` |
| Workspace overlay on step 4 or 5 | `jailoc-<workspace>:<content-hash>` |

With an external `ca_bundle` selected, the tags of the images jailoc builds also depend on the bundle's digest; the exact form is internal.

---

See the [custom images how-to](../how-to/custom-images.md) for practical instructions.
