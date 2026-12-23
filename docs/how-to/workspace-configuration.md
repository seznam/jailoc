# How to configure workspaces

This guide shows how to define and tune workspaces in jailoc's configuration file. For every field, its type and its validation rules, see the [Configuration reference](../reference/configuration.md).

Separate guides cover [network access](network-access.md) (`allowed_hosts`, `allowed_networks`), [custom images](custom-images.md) (`image`, `dockerfile`, `build_context`), [SSH and Git passthrough](ssh-git-passthrough.md) (`ssh_auth_sock`, `gpg_agent`), [coding agents](coding-agents.md) (`agent`, `agents`), [proxy routes](proxy-routes.md) (`proxy`) and the [desktop](desktop.md) (`desktop`).

## Find the config file

jailoc reads:

```text
~/.config/jailoc/config.toml
```

The file is created on first run with a `default` workspace in place. Edit it with any text editor.

To use another file, pass `--config` or set `JAILOC_CONFIG`:

```sh
jailoc --config ~/work/jailoc.toml up
export JAILOC_CONFIG=~/work/jailoc.toml
```

The file must exist. Give its workspaces names that no other configuration file uses: VMs are identified by workspace name alone. See [File location](../reference/configuration.md#file-location).

## Select a workspace

Commands use the workspace whose `paths` contain the current directory, the most specific one if several do, and fall back to `default`. Given these two workspaces:

```toml
[workspaces.broad]
paths = ["/home/you/projects"]

[workspaces.specific]
paths = ["/home/you/projects/api"]
```

- `jailoc up` from `/home/you/projects/api/src` selects `specific`.
- `jailoc up` from `/home/you/projects/other` selects `broad`.

To pick a workspace explicitly, pass its name:

```bash
jailoc up api
jailoc -w api sessions
```

See [Workspace resolution](../reference/cli.md#workspace-resolution) for the exact order.

## Define a workspace

Each workspace is a `[workspaces.<name>]` section. Most workspaces set `paths`; the first path is the working directory. A workspace without `paths` starts in `/home/agent`.

```toml
[workspaces.default]
paths = ["/home/you/projects/myproject"]
```

Each path is shared into the VM read-write at its original absolute path, so `/home/you/projects/myproject` has the same path inside the guest. Files the agent creates there belong to your host user.

Each path must be an existing directory: create missing project directories or remove stale paths, otherwise `jailoc up` fails.

!!! note
    `~` expands to your home directory. System directories such as `/usr`, `/etc`, `/var`, `/home/agent` and `/tmp` are rejected, and so are your home directory itself, credential directories such as `~/.ssh` and jailoc's own directories; see [`paths`](../reference/configuration.md#paths).

## Give a workspace several paths

List more than one directory when the agent needs several repositories at once:

```toml
[workspaces.api]
paths = [
  "/home/you/projects/api",
  "/home/you/projects/shared-libs",
]
```

Each workspace gets its own VM. Define as many `[workspaces.<name>]` sections as you need.

## Set environment variables

Pass variables to agent sessions with `env`, or load them from files with `env_file`. Env files must exist at config load time and use `.env` format (`KEY=VALUE`, `#` comments, quoted values).

```toml
[defaults]
env = ["GOPRIVATE=*.example.com"]
env_file = ["~/.config/jailoc/shared.env"]

[workspaces.api]
paths = ["/home/you/projects/api"]
env = ["LOG_LEVEL=debug"]
```

`env` entries override `env_file` entries with the same key.

!!! note
    Keys jailoc sets itself, such as `JAILOC_WORKSPACE` and `SSH_AUTH_SOCK`, are rejected. See [`env`](../reference/configuration.md#env) for the list.

For tokens and passwords, use [secrets](secrets.md) instead of `env`.

## Share extra directories with mounts

`mounts` are live, two-way shares of directories. Each entry has the form `host:guest[:mode]`, where `mode` is `ro` or `rw` (the default). On the guest side, `~` stands for `/home/agent`.

```toml
[defaults]
mounts = ["~/.config/ai-instructions:/home/agent/.config/ai-instructions:ro"]
```

Per-workspace `mounts` override `[defaults]` entries with the same guest path. To drop a default mount for one workspace, give it an empty host side:

```toml
[workspaces.my-project]
paths = ["/home/you/projects/my-project"]
mounts = [":/home/agent/.config/ai-instructions"]
```

!!! warning
    Mounts share directories only. A mount whose host side is a file fails `jailoc up` with `shares directories only; use snapshots`. Use [`snapshots`](#snapshot-files-into-the-workspace) for single files.

A read-write mount creates a missing host directory. A read-only mount with a missing host directory fails `jailoc up` with `does not exist`, so a typo in a path doesn't leave an empty share.

!!! note
    System directories and credential directories such as `~/.ssh`, `~/.gnupg`, `~/.aws` and `~/.kube` are rejected as host paths, and so are directories that contain them (`~`, `~/.config`, `~/.cache`). To give the agent one credential from such a directory, use a [file secret](secrets.md#pass-a-credential-file). The full list and the guest destination rules are in [`mounts`](../reference/configuration.md#mounts).

## Snapshot files into the workspace

For single files, or when the workspace should get a frozen copy instead of the host original, use `snapshots`:

```toml
[workspaces.myproject]
paths = ["~/src/myproject"]
snapshots = [
  "~/.npmrc:/home/agent/.npmrc",
  "~/.config/git/ignore:/home/agent/.config/git/ignore",
]
```

- Each snapshot is copied when the VM starts and is read-only inside the guest, even for root. Nothing the workspace does reaches the host original.
- Run `jailoc reload` to pick up host edits and added or removed entries.
- A destination can't overlap a shared path (a workspace path or a `mounts` destination). Symlink handling and the other rules are in [`snapshots`](../reference/configuration.md#snapshots).
- Credential directories such as `~/.config/gh` can't be snapshotted. For the GitHub CLI, pass a token as an env secret instead (see [Pass a credential file](secrets.md#pass-a-credential-file)).

## Install binaries into the workspace

To put a pinned tool on `PATH` without building an image, list it in `binaries`. Each entry needs an HTTPS `url` and the `hash` of the download:

```toml
[defaults]
binaries = [
  { url = "https://example.com/releases/tool-linux-arm64", hash = "sha256:<64 hex digits>", name = "tool" },
]

[workspaces.myproject]
binaries = [
  { url = "https://example.com/releases/other-linux-arm64.tar.gz", hash = "sha256:<64 hex digits>", extract = "other-1.2/bin/other", name = "other" },
]
```

Get the hash from the publisher or compute it from a download you trust, for example `sha256sum tool-linux-arm64`. It is the digest of the file the URL serves, not of a file inside an archive.

- jailoc downloads on the host, so the VM's network rules don't apply and the host needs to reach the URL. A download whose digest doesn't match is rejected.
- jailoc doesn't detect the architecture. Use the URL of the build that matches the guest.
- Without `extract`, the download is installed as is, also when it is an archive. With `extract`, the download must be a `tar.gz` or `zip` (detected by content) and `extract` the exact entry path of one regular file in it, as stored in the archive (no `./` is added or removed); jailoc installs only that file.
- The file lands in `/usr/local/bin/<name>`, read-only and executable, even for root. `name` defaults to the basename of `extract`, else of the URL path. Set `name` when the URL names no file and `extract` is unset, or when the default isn't a valid name.
- A binary can shadow a regular tool of the same name that the image provides. Pick a `name` that doesn't clash with a tool you still need.
- A workspace entry replaces a `[defaults]` entry with the same name. To drop an inherited binary, add `{ url = "", name = "tool" }` to the workspace.
- Two entries with the same name in one section are rejected.
- `jailoc up`, `jailoc reload` and `jailoc restart` install the entries again. A download or verification failure fails the command.

Downloads are cached on the host and checked again on every use, so a cached binary needs no network. The name rules, size limits and cache are in [`binaries`](../reference/configuration.md#binaries).

## Publish ports

To reach a service in the VM from the host, publish its port:

```toml
[workspaces.myproject]
ports = [3000, "8080:80"]
```

`3000` makes guest port 3000 available on host `127.0.0.1:3000`; `"8080:80"` makes guest port 80 available on host `127.0.0.1:8080`. Services listening on `0.0.0.0`, `192.168.127.2`, `127.0.0.1` or `[::1]` inside the guest are all reachable, as are containers started with `docker run -p`.

### Complete browser login

A tool in the guest that signs in through a browser invokes `xdg-open` or `$BROWSER` with an authorization URL. jailoc captures that URL when it has an explicit `http` loopback `redirect_uri` (`localhost`, `127.0.0.1` or `[::1]`, port 1024-65535) and the tool already listens on that port in the guest. No `ports` entry is needed. jailoc keeps at most 8 pending logins, each valid for 3 minutes.

For such a login, jailoc binds the callback listener on host `127.0.0.1:<port>` and then opens the exact captured URL in the default browser of the host. It needs no extra command and shows no prompt. The host opener is a fixed program started without a shell: `/usr/bin/open` on macOS, `xdg-open` from `PATH` on Linux. It runs with the desktop environment that `jailoc up` inherited when it started the workspace.

1. Start the login in the workspace, for example in a `jailoc shell` session.
2. Finish the login in the host browser that opens. The single-use listener passes the callback to the guest and closes, so a tool such as Claude Code receives its loopback callback without you pasting anything.

The opener in the guest exits 0 only when the host accepted the launch. That doesn't mean a browser window opened or the login completed.

!!! warning
    The guest chooses the URL, and jailoc opens it without an allowlist, provider check or consent prompt. A compromised guest can make your host browser, with its existing logins, load any validated `http` or `https` page. See [OAuth link handoff](../explanation/security-boundaries.md#oauth-link-handoff).

Only opener calls with a loopback redirect qualify; device and manual-code flows stay manual. Claude Code account login can also print a hosted manual-code URL that differs from the browser URL it passes to the opener. jailoc opens the captured browser URL; don't rewrite it or swap in the printed one.

If the host can't launch a browser, the opener exits non-zero and the tool sees a failed open. Unsupported `xdg-open` calls and non-loopback URLs also exit non-zero. When the launch of an eligible login fails, its callback and link stay available for 3 minutes. Recover from a host terminal; a normal login doesn't need these commands:

```bash
jailoc auth myproject
jailoc auth myproject --open
```

The first command prints the exact URL to stdout; `--open` launches it again and prints only the origin. With several pending logins, select one with `--port`. See [`jailoc auth`](../reference/cli.md#jailoc-auth).

On Linux, a VM started from a headless SSH session may have no desktop session or no `xdg-open`, so the automatic launch can fail. Run `jailoc auth --open` from a terminal on the host desktop, or run `jailoc restart` from the desktop session. A fake `DISPLAY` doesn't help.

A running workspace keeps the binary it booted with. After upgrading jailoc, run `jailoc restart` for the workspace to get automatic opening. Until then, `jailoc auth --open` recovers a login only if a pending link is available.

!!! note
    A `ports` entry for the same callback port also opens the browser automatically, but `jailoc auth` doesn't list the login as pending. The login qualifies only if its `redirect_uri` matches the forwarded loopback port, not a hosted manual-code URL. Otherwise remove the entry and restart the workspace to use the handoff.

When the browser doesn't open or `jailoc auth` finds nothing, see [Browser login link is missing](troubleshooting.md#browser-login-link-is-missing).

## Reach host services

The network broker blocks the guest from the host. `host_ports` opens a hole for one host service, such as a local MCP server or a browser started with `--remote-debugging-port`.

!!! warning
    Each entry gives the agent the same access to that service as a local process on the host. A browser debugging port controls the browser with all its logins, and a container runtime socket is root on the host. jailoc warns about both. Add only services you would let the agent use.

```toml
[workspaces.myproject]
host_ports = [9222, "8931:3845", "7100:~/.cache/mcp.sock"]
```

`9222` relays guest port 9222 to host `127.0.0.1:9222`. `"8931:3845"` relays guest port 8931 to host `127.0.0.1:3845`. `"7100:~/.cache/mcp.sock"` relays guest port 7100 to a host Unix socket. The host service must listen on `127.0.0.1` (or the socket path).

In the guest, connect to `localhost:9222` (unless a guest process already listens on that port), `host.jailoc.internal:9222`, `host.docker.internal:9222` or `192.168.127.1:9222`. See [`host_ports`](../reference/configuration.md#host_ports) for reserved guest ports and merging.

For example, attach Playwright MCP to a host Chrome:

```bash
# on the host, with a dedicated profile
google-chrome --remote-debugging-port=9222 --user-data-dir="$HOME/.cache/jailoc-chrome"
# in the guest
npx @playwright/mcp --cdp-endpoint http://localhost:9222
```

To run Chrome inside the VM instead, with no host browser or `host_ports` entry, enable [`desktop.chrome`](desktop.md#run-chrome-for-agents). Chrome then listens on guest port 9222, which `ports` and `host_ports` can't use while it is on, so drop a `9222` entry from `host_ports` first.

To cut access, remove the entry and run `jailoc reload`. Open connections are closed.

## Run services in the VM

To keep a program running in the VM, such as a dev server or a remote IDE server, list it in `services`. The VM starts it with the workspace and again whenever it exits:

```toml
[[workspaces.myproject.services]]
name = "web"
command = ["npm", "run", "dev", "--", "--host", "0.0.0.0", "--port", "3000"]
```

See [Keep services running in the VM](services.md) for logs, reloads, keeping state across restarts and an Orca server example.

## Protect Git hooks and configuration

Workspace paths are shared read-write, including `.git`. Git on the host runs hooks and commands named in `.git/config` (such as `core.fsmonitor`), so an agent that writes there can run code on your host. `protect_git` prevents it:

```toml
[workspaces.myproject]
protect_git = true
```

!!! warning
    `protect_git = true` disables `sudo` and Docker in that workspace. Combining it with `enable_docker = true` is rejected.

!!! warning
    Only repositories that exist at `jailoc up` are covered. Repositories the agent creates or clones later aren't protected until the next restart, and repositories inside dependency and cache directories such as `node_modules`, `.venv` and `.cache` aren't searched. Files that tools run from the working tree, such as `Makefile` or `package.json` scripts, aren't covered either. The protection is enforced inside the guest; it holds against the agent, not against an exploit of the guest kernel.

At every `jailoc up`, jailoc finds the repositories under the workspace paths and read-write `mounts` and makes their hooks and Git configuration read-only inside the VM. A missing `.git/config` is created empty, and these git directories can't be renamed or removed. `jailoc up` fails when it can't protect a file safely, for example because of a symbolic link on the path, an extra hard link or an oversized configuration. The complete list of protected files, skipped directories and failure conditions is in [`protect_git`](../reference/configuration.md#protect_git).

## Use Docker inside the VM

Docker is off by default. Turn it on for a workspace, or for all of them in `[defaults]`:

```toml
[workspaces.my-project]
enable_docker = true
```

!!! warning
    `enable_docker = true` together with `protect_git = true` is rejected. An image used directly (`image`) must contain `dockerd`; otherwise `enable_docker = true` fails `jailoc up`.

Changing `enable_docker` takes effect after `jailoc restart`, which rebuilds the image. In the images it builds, jailoc adds Docker CE with the `buildx` and `compose` plugins. The guest then runs its own Docker daemon.

Images, containers and volumes live on a data disk that survives `jailoc down`; `jailoc down --purge` deletes it. The disk is 20 GiB unless you set `docker_disk`:

```toml
[workspaces.myproject]
enable_docker = true
docker_disk = "100g"
```

The disk is a sparse file, so it takes host space only for data written to it. Raising `docker_disk` grows the disk and its file system after `jailoc restart`. The disk can't shrink; to make it smaller, delete it with `jailoc down --purge`. With `isolated_build`, the workspace's builder VM gets a data disk of the same size.

## Set CPU and memory

```toml
[defaults]
cpu = 2.0
memory = "4g"

[workspaces.heavy-agent]
cpu = 8.0
memory = "16g"
```

Workspace values override defaults. Without either, the VM gets 2 vCPUs and `4g`. `cpu` is rounded up to whole vCPUs. `memory` must be at least `512m`; see [`cpu`, `memory`, `docker_disk`, `state_disk` and `cache_disk`](../reference/configuration.md#cpu-memory-and-docker_disk) for the format. The limits apply to the whole VM, including its Docker daemon.

The persistent disks have limits of their own: `state_disk` (`"10g"` by default) holds the agent's state and `cache_disk` (`"20g"` by default) holds `~/.cache`. Both are sparse, so they are caps, not reservations, and neither can shrink:

```toml
[workspaces.heavy-agent]
cache_disk = "50g"
```

Inside the VM, jailoc swaps to compressed memory (zram, half of `memory`) and trims part of the file cache every minute; freed pages are reported to the host through the balloon device. See [Resource use](../explanation/resource-use.md).

## Set the size, storage and expiry of /tmp

`/tmp` lives in the VM's memory, is limited to `1g` and removes entries unused for `8h`. Change these with `tmp_storage`, `tmp_size` and `tmp_ttl`, in `[defaults]` or per workspace:

```toml
[workspaces.build]
tmp_size = "4g"
```

With `tmp_storage = "ram"` (the default), `/tmp` counts against `memory`. A large `tmp_size` is only a cap, so keep `memory` big enough for what the agent really writes. For big builds or test artifacts, move `/tmp` to a disk of its own:

```toml
[workspaces.build]
tmp_storage = "disk"
tmp_size = "20g"
```

The disk is private to the workspace and starts empty at every VM start. It needs at least `16m`, and ext4 metadata makes the usable space somewhat smaller than `tmp_size`. The host stores only the blocks that were written. The image must contain `mkfs.ext4` (`e2fsprogs`); see [custom images](custom-images.md#know-what-the-image-must-provide).

To keep files in `/tmp` as long as the VM runs, disable the expiry:

```toml
[workspaces.build]
tmp_ttl = "0"
```

Use a shorter or longer duration (`"30m"`, `"24h"`) to tune it. Only `/tmp` is cleaned: a long job can still fill it before the TTL passes, and `/var/tmp`, the persistent home and a `TMPDIR` pointing elsewhere are left alone. Sessions get `TMPDIR`, `TMP`, `TEMP` and `GOTMPDIR` set to `/tmp` unless the image or your `env` sets them. `tmp_ttl` applies with `jailoc reload`; `tmp_storage` and `tmp_size` need `jailoc restart`. See the [reference](../reference/configuration.md#tmp_storage-tmp_size-and-tmp_ttl) for the cleanup rules, and `jailoc status` for how full `/tmp` is.

## Apply changes to a running workspace

After editing the config, apply it without restarting:

```bash
jailoc reload myproject
```

These apply live: network rules, DNS filtering, `ports`, `host_ports`, `ssh_auth_sock`, `gpg_agent`, `ca_bundle`, `snapshots`, `binaries`, `env`, `env_file`, `tmp_ttl`, `proxy` routes, `services` and secrets. Running sessions and services keep their old environment.

`ca_bundle` applies live to the VM's trust store only. Trust that image builds baked into the image changes only with a rebuild: after you change or disable `ca_bundle`, `jailoc reload` reports that `jailoc restart` is required, and the VM and its sessions keep running until you restart. See [Build with a private CA](custom-images.md#build-with-a-private-ca).

Other changes need a new VM: `paths`, `mounts`, `cpu`, `memory`, `docker_disk`, `state_disk`, `cache_disk`, `tmp_storage`, `tmp_size`, `enable_docker`, `desktop`, `protect_git` and the image. A VM started by a jailoc release that predates live proxy reloads also needs a restart for `proxy` changes (see [proxy routes](proxy-routes.md#apply-changes)). `jailoc reload` lists them. Apply them with `jailoc restart`, which ends running sessions.

Concurrent reloads of one workspace run one at a time.
