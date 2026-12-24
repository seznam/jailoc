# CLI Reference

## Synopsis

```text
jailoc [path] [flags]
jailoc [command] [flags]
```

`jl` is available as a shorter alias for `jailoc` when installed via Homebrew or unpacked from the release archive.

## Global Flags

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--workspace` | `-w` | `default` | Target workspace name. Overrides path-based auto-detection where applicable. |
| `--no-color` | | `false` | Disable colored output. |
| `--config` | | `$JAILOC_CONFIG`, else `~/.config/jailoc/config.toml` | Configuration file to use. See [configuration file location](configuration.md#file-location). |
| `--verbose` | `-v` | off | Print diagnostic output to standard error. Repeatable: `-v` shows major steps, timings, the image builder choice and when VM supervisors start, become ready or begin stopping. `-vv` adds debug details such as CA stage checks and supervisor reuse, restart or startup failure. `-vvv` adds trace details such as SIGTERM delivery. Each level includes the lower ones. Standard output and log file levels are unchanged. |

Verbosity doesn't stream detached supervisor or guest output. See [`jailoc logs`](#jailoc-logs) for which log files the CLI displays.

### Workspace resolution

Commands pick the workspace in this order:

1. The `[workspace]` argument, for commands that accept one.
2. The `--workspace` flag.
3. The workspace whose `paths` entry is the longest prefix of the current directory. If several workspaces tie on the deepest match, the command fails and asks for `-w`.
4. `default`.

Exceptions:

- **`--all` (`-A`)**: `up`, `down`, `restart`, `reload` and `status` act on every configured workspace one after another, in name order, and do not take a `[workspace]` argument or `--workspace`. A failure in one workspace does not stop the others; the command reports all failures and exits non-zero.
- **`jailoc add`**: matches the path being added instead of the current directory. With `--workspace`, the added path must lie under one of that workspace's paths.

---

## Commands

### `jailoc`

Open a session of the workspace's coding agent in the workspace VM.

```text
jailoc [path] [flags]
```

- The target directory is `path` (`~` is expanded) or the current working directory, and must be a directory.
- Without `--workspace`, the workspace is resolved from the target directory.
- When the directory is not under any path of the workspace, jailoc asks whether to add it.
- When several workspaces match the directory at the same depth, jailoc fails and asks for `--workspace`.
- If the workspace VM is not running, jailoc starts it as [`jailoc up`](#jailoc-up) does.
- It checks that the agent binary is on `PATH` in the VM and runs the agent (see [Coding agents](configuration.md#coding-agents)) over SSH, in a detachable session whose working directory is the target directory.
- Without flags, it attaches to the session already running in the target directory, or starts one.
- `--session` and `--continue` always start a new session.
- The detach keys (`Ctrl-b`, then `d`, by default) or closing the terminal detach; the agent keeps running. Typing `Ctrl-b` twice sends one `Ctrl-b` to the agent.
- Attaching from a second terminal takes the session over and detaches the first one.

| Flag | Short | Description |
|------|-------|-------------|
| `--new` | | Start a new agent session instead of attaching to the one running in the target directory. |
| `--attach ID` | | Attach to the agent session with this ID (see [`jailoc sessions`](#jailoc-sessions)). |
| `--continue` | `-c` | Start a session that continues the agent's last conversation. |
| `--session ID` | `-s` | Start a session that continues the agent conversation with this ID. |
| `--detach-keys KEYS` | | Key sequence that detaches from the session, for example `ctrl-a,d`. Overrides [`detach_keys`](configuration.md#top-level-fields). Default `ctrl-b,d`. |
| `--version` | `-V` | Print the jailoc version. |

Mutually exclusive flags:

- `--session` with `--continue`
- `--new` with `--attach`
- `--attach` with `--session` or `--continue`

See the [sessions how-to](../how-to/sessions.md).

---

### `jailoc up`

Start a workspace VM.

```text
jailoc up [workspace] [flags]
```

1. Validates secret sources on the host.
2. Builds the workspace image with the host Docker daemon or in a builder VM (see [Image Resolution](image-resolution.md)). A selected external [`ca_bundle`](configuration.md#image-builds-with-a-ca-bundle) always builds in a builder VM and fails with `builder = "docker"`.
3. Converts its layers into read-only EROFS images in the VM image cache.
4. Boots them as the root file system of the workspace VM behind the host-side network broker.
5. Delivers `env` and secrets to the guest.

Before building or booting anything, `jailoc up` of a stopped workspace (also the auto-start of `jailoc`) refuses to start when a read-write share of the workspace or of a running workspace VM exposes a build input, or when its read-write shares expose the build inputs of another configured workspace. See [Build inputs and read-write shares](image-resolution.md#build-inputs-and-read-write-shares).

When the VM already runs, `jailoc up` does what [`jailoc reload`](#jailoc-reload) does.

| Flag | Short | Description |
|------|-------|-------------|
| `--all` | `-A` | Start every configured workspace, in name order. |

---

### `jailoc down`

Stop a workspace VM.

```text
jailoc down [workspace] [flags]
```

- Shuts down the workspace VM and its network broker. All agent sessions end.
- Keeps the persistent home directories (the [agent's state directories](configuration.md#coding-agents) and `~/.cache`).

| Flag | Short | Description |
|------|-------|-------------|
| `--all` | `-A` | Stop every configured workspace. Combined with `--purge`, purges every workspace. |
| `--purge` | | Also delete the workspace state listed below. Fails while another jailoc process starts the workspace or its VM processes still run. |

**`--purge` deletes**

- The VM state.
- The persistent home directories.
- The Docker data disk of the workspace VM.
- Any cached `from_command` secrets in the system keychain. The command fails if an entry can't be deleted; the next purge retries it.
- The workspace's [inspection CA](../explanation/network-isolation.md#the-inspection-ca). The next start creates a new one.
- With `isolated_build`, the workspace's builder VM and build cache.
- The files jailoc generated for the workspace: `~/.cache/jailoc/<workspace>/` (the generated TUI configuration and plugin) and `workspaces/<workspace>/` next to the active [configuration file](configuration.md#file-location) (for example the copied `ca_bundle`). The next start creates them again.

**`--purge` keeps**

- Named agent [profiles](configuration.md#agent-profiles).
- The workspace's entry in the configuration file.
- The `<workspace>.secret-cache.lock` and `<workspace>.secret-cache.gen` files next to the VM state in `~/.cache/jailoc-vm/workspaces/`. The generation file stops a command that started before the purge from filling the secret cache again, so deleting it would reopen that race.

---

### `jailoc du`

Show the host disk space the workspace VMs and jailoc's shared caches take.

```text
jailoc du [workspace] [flags]
```

- Without a workspace (and without `-w`), lists every workspace state directory under `~/.cache/jailoc-vm/workspaces`, configured or not, then the shared caches and the total. With a workspace, lists only that one.
- `ALLOCATED` is the host space the files take; `APPARENT` is their size. Disk images are sparse, so the two differ.
- `CLEAN` names the [`jailoc clean`](#jailoc-clean) category that deletes the entry; `-` means `jailoc clean` never deletes it.
- For a running workspace, the guest's view follows the table: used and free space of `~/.cache`, `/tmp` and, with `enable_docker`, `/var/lib/docker`, and the 20 largest entries of `~/.cache`. It shows `usage unknown` when the guest can't be reached or runs a jailoc guest that predates `du` (`jailoc restart` updates it).

| Entry | Path in the state directory | `CLEAN` |
|-------|-----------------------------|---------|
| `agent state` | `state.img` | `-` |
| `cache disk` | `cache.img` (`~/.cache`) | `cache` |
| `docker disk` | `docker.img` | `docker` |
| `tmp disk` | `tmp.img` | `tmp` |
| `builder disk` | `builder/docker.img` of an `isolated_build` builder | `builder` |
| `archived homes` | `legacy-home/`, `legacy-home-<n>/` | `legacy-home` |
| `logs` | `up.log`, `supervisor.log`, `broker.jsonl*`, `microvm/vm.log`, `microvm/console.log*`, also of the isolated builder | `logs` |
| `other` | everything else, such as the boot root | `-` |

Shared entries are `image cache` (`images`), `VM runtimes` (`runtime`, unpacked runtimes and guest binaries), `downloaded binaries` (`runtime`, the cache of [`binaries`](configuration.md#binaries) downloads in `~/.cache/jailoc-vm/binaries/`), the shared builder's `builder disk` and `logs`, and `agent profiles` (`~/.local/share/jailoc/profiles`, never cleaned).

| Flag | Short | Description |
|------|-------|-------------|
| `--json` | | Print the report as JSON. |

```text
                         ALLOCATED  APPARENT  CLEAN
myproject (running)      6.4 GiB    50.1 GiB
  cache disk             4.1 GiB    20 GiB    cache
  agent state            1.2 GiB    10 GiB    -
  docker disk            1.0 GiB    20 GiB    docker
  logs                   18 MiB     18 MiB    logs
  other                  96 MiB     96 MiB    -
shared                   3.2 GiB    3.2 GiB
  image cache            2.9 GiB    2.9 GiB   images
  VM runtimes            310 MiB    310 MiB   runtime
  downloaded binaries    24 MiB     24 MiB    runtime
total                    9.6 GiB    53.3 GiB

Inside myproject:
  ~/.cache         4.0 GiB of 19.5 GiB used, 14.5 GiB free
  /tmp             12 MiB of 1 GiB used, 1012 MiB free
  largest in ~/.cache:
    go-build                 2.6 GiB
    go-mod                   1.1 GiB
```

---

### `jailoc clean`

Free host disk space taken by workspace caches, logs and unused images.

```text
jailoc clean [workspace] [flags]
```

- Without a workspace (and without `-w`), cleans every stopped workspace and the shared caches. With a workspace, cleans only that workspace, including its `isolated_build` builder.
- Every category is on by default; turn one off with `--<category>=false`.
- Never deletes the agent state (`state.img`) of a configured workspace, the agent [profiles](configuration.md#agent-profiles), the jailoc log or anything in the host Docker daemon.
- Refuses a running workspace: stop it, clean it and start it again with `jailoc down <workspace>`, `jailoc clean <workspace>`, `jailoc up <workspace>`. Without a workspace argument, running workspaces are skipped with a warning.
- Skips a builder whose build is in progress, with a warning.
- Skips, with a warning, workspaces whose VM state directories overlap through a symbolic link under `~/.cache/jailoc-vm/workspaces` (one is, contains or lies in the other); a named one fails.
- Lists what it deletes and asks for confirmation; without a terminal it fails unless `--yes` is given. Prints the freed space afterwards.
- Deleted disks are created empty and formatted at the next start.

| Flag | Short | Description |
|------|-------|-------------|
| `--cache` | | Delete the cache disk, `cache.img` (`~/.cache`: Go, npm, Bun and NuGet caches). Default `true`. |
| `--docker` | | Delete the workspace's Docker data disk with its images, containers and volumes. Default `true`. |
| `--tmp` | | Delete a `tmp.img` left behind by a VM that didn't stop cleanly. Default `true`. |
| `--builder` | | Delete the Docker data disk of builder VMs: the build cache and built images. Default `true`. |
| `--logs` | | Delete the VM, supervisor, console, network broker and start logs. Default `true`. |
| `--legacy-home` | | Delete the archived home directories, `legacy-home/` and `legacy-home-<n>/`. Default `true`. |
| `--images` | | Delete images and layers of the VM image cache that no workspace, builder or the `[vm]` runtime settings reference and that are older than one hour. Default `true`; only without a workspace argument: `--images` with one fails. |
| `--runtime` | | Delete unpacked VM runtimes and guest binaries that no workspace or builder references and that are older than one hour, and cached [`binaries`](configuration.md#binaries) downloads whose digest no `binaries` entry in `[defaults]` or any workspace names and that are older than one hour. The runtime part is skipped with a warning while a VM is starting. Default `true`; only without a workspace argument: `--runtime` with one fails. |
| `--orphans` | | Delete the whole VM state of workspaces that are not in the configuration, agent state included. A state directory that is a symbolic link is kept with a warning. Default `false`. |
| `--yes` | `-y` | Don't ask for confirmation. |

```bash
jailoc clean                     # everything except agent state
jailoc clean myproject --docker=false
jailoc clean --orphans -y
```

### `jailoc restart`

Stop and start a workspace VM with the current configuration.

```text
jailoc restart [workspace] [flags]
```

- Equivalent to `jailoc down` followed by `jailoc up`: rebuilds the workspace image and ends running sessions. A rebuild applies a changed or disabled `ca_bundle` to the image's trust.
- If the workspace is not running, starts it.
- Refuses to start, before building or booting anything, when a read-write share exposes a build input (see [`jailoc up`](#jailoc-up)).

| Flag | Short | Description |
|------|-------|-------------|
| `--all` | `-A` | Restart every running workspace. Stopped workspaces stay stopped. |

---

### `jailoc reload`

Apply configuration changes to a running workspace VM without restarting it.

```text
jailoc reload [workspace] [flags]
```

**Updated live**

- Network policy: `allowed_hosts`, `allowed_networks`, `network.filtered_dns`, `network.dns_upstream`, `network.dns_blocked_zones`, and turning `network.ipv6` off (turning it on needs `jailoc restart`)
- Upstream proxy: `network.upstream_proxy`; a `command` helper runs again with `JAILOC_UPSTREAM_EVENT=reload`, and a failed run keeps the previous result (see [`upstream_proxy`](configuration.md#defaultsnetworkupstream_proxy))
- Published `ports`
- SSH agent: `ssh_auth_sock`, with the socket read again from `$SSH_AUTH_SOCK`
- GPG agent: `gpg_agent`, with the socket looked up again with `gpgconf` and the public keys imported again
- `ca_bundle`, for the VM's trust store. A change that affects the image's trust (a changed bundle, or `ca_bundle = false`) is listed as needing `jailoc restart`; reload doesn't rebuild the image or interrupt sessions. See [Image builds with a CA bundle](configuration.md#image-builds-with-a-ca-bundle).
- `snapshots`, including the Git configuration and `known_hosts`: every reload copies the sources again, adds new entries and removes dropped ones
- `binaries`: every reload installs the entries again, from the host cache when its content verifies and by download otherwise, adds new entries, replaces changed ones and removes dropped ones. A failed download or verification fails the reload
- `env`, `env_file` and secrets
- `timezone`, or the host's current zone when it is unset
- `tmp_ttl`
- `services`: added services start, removed ones stop and those whose `command` changed restart, after the secrets are delivered (see [`services`](configuration.md#services))

**Needs a new VM**

`jailoc reload` lists these changes, and [`jailoc restart`](#jailoc-restart) applies them:

- `paths` and `mounts`, including `agents.<name>.mounts`
- the agent's `profile`

`jailoc reload` never rebuilds and cannot change shares. When the running VM's read-write shares expose the build inputs of any configured workspace, it prints a `WARNING`; the affected builds are refused until the shares change and the workspace is restarted. See [Build inputs and read-write shares](image-resolution.md#build-inputs-and-read-write-shares).
- `cpu`, `memory`
- `enable_docker`, the `desktop` table (`enable`, `chrome`, `chrome_version`), the set of guest ports the `proxy` routes use (renaming a route, changing `auth`, or adding one on a port already in the set is applied by `jailoc reload`), `protect_git`
- `tmp_storage`, `tmp_size`
- the working directory (first entry of `paths`, or `/home/agent` when `paths` is empty)
- the jailoc guest, after a jailoc upgrade that changed the protocol between jailoc and the guest

| Flag | Short | Description |
|------|-------|-------------|
| `--all` | `-A` | Reload every running workspace. Stopped workspaces are skipped. |
| `--purge-cache` | | Evict cached `from_command` secrets with a `ttl` from the system keychain and run their commands again. Fails if an entry can't be deleted; the next purge retries it. |

**Caveats**

- Fails when the workspace is not running.
- Running sessions keep running with their old environment; sessions started afterwards get the updated `env`, `env_file` entries and env secrets.
- Files opened before a reload keep their old snapshot content.
- Concurrent reloads of one workspace, including those `jailoc up` starts, wait for each other and run one at a time.
- Changes to `proxy` routes apply on reload. A VM started by a jailoc release that predates live proxy reloads keeps the guest ports of its `proxy` routes reserved until a restart, even when the configuration dropped `proxy`; a reload whose `host_ports` or `ports` use one of them fails and asks for [`jailoc restart`](#jailoc-restart).
- A running VM keeps its desktop port (6080) and, with Chrome, its debugging port (9222) reserved until a restart, even when the configuration dropped `desktop`. If a new `host_ports`, `ports`, or `proxy` entry uses such a port, reload asks for [`jailoc restart`](#jailoc-restart).

---

### `jailoc status`

Show the agent of the workspace (with the package version jailoc installs and extra `args`) and whether its VM is running.

```text
jailoc status [workspace] [flags]
```

**Shown for a running VM**

- Uptime, CPUs, memory and Docker disk.
- The storage mode, configured size, cleanup TTL, and used, free and total capacity of `/tmp` (`Tmp` warns when `/tmp` is 90% full or more, and shows `unknown` when the guest can't be reached).
- Where the agent's persistent home directories live: the named [profile](configuration.md#agent-profiles), `workspace`, or `none` for `profile = false`.
- The number of agent sessions.
- With `network.upstream_proxy`: the state of the proxy and its last error.
- Whether the VM runs the current configuration:
    - `jailoc restart` is needed when a setting that needs a new VM changed (`cpu`, `memory`, `tmp_storage`, `tmp_size`, `agent`, `profile`, `enable_docker`, `desktop`, `protect_git`, `proxy` routes of a VM started by a jailoc release that predates live proxy reloads, or a jailoc upgrade that changed the guest protocol).
    - `jailoc reload` is needed when the configuration file changed after the VM started or was last reloaded.
**Shown for a stopped VM**: when it stopped and the last error.

`Data` is the VM state directory on the host.

| Flag | Short | Description |
|------|-------|-------------|
| `--all` | `-A` | Show the status of every configured workspace. |

```text
Workspace: myproject
Backend:   vm
Agent:     claude (@anthropic-ai/claude-code@2.1.318)
State:     running (supervisor pid 4242)
Started:   2026-10-31T09:12:44+01:00 (up 2h5m)
Resources: 2 CPUs, 4096 MiB memory
Profile:   workspace
Tmp:       ram, 1 GiB, cleanup after 8h;
12 MiB of 1 GiB used (1%), 1012 MiB free
Sessions:  2 (1 attached); `jailoc sessions myproject` lists them
Config:    changed since the VM started; `jailoc reload myproject` applies it
Data:      ~/.cache/jailoc-vm/workspaces/myproject
```

---

### `jailoc list`

List every configured workspace.

```bash
jailoc list
```

Alias: `jailoc ls`.

Columns: workspace and its agent, whether its VM is running, the agent sessions of a running VM (and how many have a terminal attached), and its paths. `*` marks the workspace of the current directory.

```text
  WORKSPACE  AGENT      STATE    SESSIONS        PATHS
  default    opencode   running  0               ~/projects
* myproject  claude     running  2 (1 attached)  ~/projects/myproject
  scratch    opencode1  stopped  -               -
```

`SESSIONS` shows `?` when jailoc cannot reach a running VM within 5 seconds.

---

### `jailoc logs`

Print the workspace logs and the supervisor log for its selected builder VM, if present.

```text
jailoc logs [workspace] [flags]
```

Prints these logs, in this order:

1. The log of the workspace's last `jailoc up` (`up.log`): its steps with their durations, Docker pulls, builds and build steps, image size and conversion.
2. The builder VM supervisor log, when the builder has one. Each line starts with `[shared builder] ` for the shared builder or `[builder] ` for the workspace's `isolated_build` builder.
3. The workspace VM supervisor log.
4. The workspace guest console log.

The shared builder serves every workspace, so its log can come from an earlier build or another workspace's. A shared builder log alone doesn't count as workspace logs: without the workspace's own logs the command reports that there are none. An isolated builder's log does count. The builder's guest console log isn't included; see [Builder VM disk is full](../how-to/troubleshooting.md#builder-vm-disk-is-full) for its path.

When `jailoc up` fails before the workspace VM starts, check `up.log` for the error even if there are no supervisor or console logs for that attempt.

| Flag | Short | Description |
|------|-------|-------------|
| `--follow` | `-f` | Follow log output until interrupted. |

With `--follow`:

- It keeps printing what is added to all of these logs, from a running `jailoc up` and its image build through the VM boot.
- A log that the next `jailoc up` or VM start begins afresh is printed again from its start.

---

### `jailoc traffic`

Print the network activity of a workspace VM from the network broker's log. The log persists after the VM stops.

```text
jailoc traffic [workspace] [flags]
```

The output covers:

- Allowed and denied connections, with the DNS name they were looked up by.
- For allowed TCP connections: the TLS server name and ALPN, or the HTTP method, host and path (without query string).
- DNS answers.
- Names blocked by `network.filtered_dns`.
- Failed dials.
- Connections to published ports.
- Connections relayed to `host_ports`, with their host target.

| Flag | Short | Description |
|------|-------|-------------|
| `--follow` | `-f` | Keep printing new events until interrupted. |
| `--lines N` | `-n` | Number of past events to print. Default `100`; `0` prints none, `-1` all. |
| `--json` | | Print the shown events as their JSON log lines, unchanged. |
| `--all` | | Also show DHCP, NIC, SSH agent forwarding, jailoc's own SSH connections and the events of rules with [`log = false`](configuration.md#quiet-rules). |

**Output without `--json`**

- Control characters in logged values are escaped.
- DNS answers are sorted and deduplicated.
- Consecutive addresses that fill exactly one aligned block print as a CIDR prefix (`1.2.3.4/30`).
- IPv4 addresses that differ only in one octet print as a pattern listing the values of that octet (`104.16.{0-11}.34`, `10.0.0.{1,3,5-9}`).
- Both compact forms stand for exactly the answered addresses; `--json` keeps the original list.

**TLS and HTTP inspection**

- TLS connections are identified from the unencrypted ClientHello only. Their content is not decrypted, except for connections covered by a rule with an [`http` table](configuration.md#http-rules).
- For those connections `jailoc traffic` prints one line per request, after the response status is known, or when the request is denied (JSON event `l7`). The line shows protocol (`https` or `http`), method, host, path without query string, status and the deciding rule.
- A denied request adds the reason and has status `403` or `421`. Reasons: `http-no-match`, `bad-path`, `connect-denied`, `host-mismatch`, or `rule <name>`.
- A request the broker could not forward has status `502` and the error. For a failed upstream certificate check a hint says that the broker trusts only the host system roots and `ca_bundle`.

**`inspect-error` lines**

- They report a TLS handshake the guest rejected, or traffic denied after decryption because it isn't HTTP.
- They carry the connection, destination, server name, error and a hint.
- For a rejected handshake the hint says that the client doesn't trust the workspace inspection CA and that removing the `http` table from the rules matching the host passes the connection through undecrypted.
- See [Certificate error on an inspected host](../how-to/troubleshooting.md#certificate-error-on-an-inspected-host).

---

### `jailoc strace`

Print the processes started in a workspace VM.

```text
jailoc strace [workspace] [flags]
```

The output has two kinds of records:

- Started processes: time, PID, parent PID, user, working directory and command line.
- Failed processes: time, PID, exit status (`exit N`) or the signal that killed them, and command line.

The guest records every process start from boot and the exit of each recorded process. The log of the previous boot is kept as `exec.prev.jsonl` in the VM state directory.

| Flag | Short | Description |
|------|-------|-------------|
| `--follow` | `-f` | Keep printing new lines until interrupted. |
| `--lines N` | `-n` | Number of past lines to print. Default `100`; `0` prints none, `-1` all. |
| `--json` | | Print the shown records as JSON lines, unchanged. |
| `--all` | | Also show jailoc's own guest processes and processes that exit with status 0. |

- Without `--json`, control characters in logged values are escaped.
- The record is written inside the VM: root in the VM (`sudo`) can stop or alter it.
- Processes that exit before the guest reads their details show only their name.
- When the guest misses process events during a burst, failures of the processes running at that moment are not recorded.

---

### `jailoc exec`

Run a command as the agent user in a running workspace VM.

```text
jailoc exec [flags] -- COMMAND [ARG...]
```

- The command runs with the session environment and secrets.
- Its working directory is the current directory when a workspace path contains it, otherwise the first workspace path.
- When standard input is a terminal, the command gets one, including window size changes.
- The command's exit status becomes jailoc's exit status.

| Flag | Short | Description |
|------|-------|-------------|
| `--detach` | `-d` | Run the command in a new detachable session and print its ID instead of waiting for it. |

A detached command:

- Is listed by `jailoc sessions`, attached with `jailoc --attach ID` and stopped with `jailoc sessions stop ID`.
- Is not started when the command isn't found; `jailoc exec` fails instead.
- Ends when the command exits or the VM stops. It is not restarted.
- Is never picked by plain `jailoc` in the same directory.

Flags must come before the command.

---

### `jailoc shell`

Open a login shell as the agent user in a running workspace VM.

```text
jailoc shell [workspace] [flags]
```

- The shell starts in the same directory as `jailoc exec`.
- It is not a detachable session: closing the terminal ends it.

---

### `jailoc auth`

Print or re-open a pending browser login link that a tool in a workspace VM passed to `xdg-open` or `$BROWSER`. Retry and recovery only: jailoc opens the browser on its own, so a normal login needs no command.

```text
jailoc auth [workspace] [flags]
```

- The workspace must be running. The command reads the link from the network broker and doesn't boot the VM.
- The broker keeps a link only when its `redirect_uri` is an explicit `http` loopback URL (`localhost`, `127.0.0.1` or `[::1]`, port 1024-65535) and a guest listener exists on that port. Each link expires after 3 minutes; at most 8 are pending.
- When the tool calls the opener, jailoc binds the host callback listener and opens the exact captured URL in the default browser of the host: `/usr/bin/open` on macOS, `xdg-open` from `PATH` on Linux, without a shell and with the environment that `jailoc up` inherited. The opener in the guest exits 0 only when the host accepted the launch; a window opening or the login completing isn't guaranteed. It exits non-zero when the launch fails, `xdg-open` is unsupported or the URL isn't loopback. After a failed launch of an eligible login, the callback and link stay available for 3 minutes.
- A workspace running the binary of an older jailoc needs `jailoc restart` to get automatic opening. Recovery works only if a pending link is available.
- By default the exact URL is printed to stdout and guidance to stderr. Nothing is launched.
- With `--open`, the URL opens in the default browser of the host with the same fixed opener, in the environment of the invoking terminal. Only its origin, the callback port and the time left are printed.
- With several pending links, the command lists the port, origin and time left of each, without the URL, and fails until `--port` selects one.
- A `ports` entry for the same callback port also opens the browser automatically, but its login isn't listed as pending.

| Flag | Default | Description |
|------|---------|-------------|
| `--open` | `false` | Re-open the link in the default browser of the host instead of printing it. |
| `--port N` | | Select the pending link with this callback port (1-65535). |

The URL is a credential: jailoc keeps it only in memory and doesn't log it or store it on disk. Recognized OAuth queries are redacted in guest exec logs, but the printed output, terminal capture, host browser history and the opener's arguments are outside jailoc's control. The guest picks the origin of the URL that is opened automatically; see the warning in [OAuth link handoff](../explanation/security-boundaries.md#oauth-link-handoff). For the walkthrough and Linux desktop requirements, see [Complete browser login](../how-to/workspace-configuration.md#complete-browser-login) and [Browser login link is missing](../how-to/troubleshooting.md#browser-login-link-is-missing).

---

### `jailoc proxy`

Serve the `proxy` routes of running workspaces over HTTPS, and redirect plain HTTP to HTTPS, on loopback addresses. Also sets up the host for them.

```text
jailoc proxy [workspace...] [flags]
jailoc proxy install [flags]
jailoc proxy uninstall [flags]
jailoc proxy status
jailoc proxy stop
```

- Without workspace arguments, the proxy serves every running workspace that has `proxy` routes. Naming a workspace that is not running, has no routes, or whose running VM does not match its configuration is an error.
- By default the proxy runs in the background. When it already runs, the command keeps existing browser sessions and prints the active routes.
- It starts no VM, opens no browser and changes no host setting. Host setup is [`jailoc proxy install`](#jailoc-proxy-install).
- Each route is served at `https://<route>.<workspace>.jailoc.local`, with `:<https_port>` appended when [`https_port`](configuration.md#proxy-ports) isn't 443. A plain-HTTP `GET` or `HEAD` to the route's host on `http_port` is redirected (`307`) to that URL unless the route sets `https_redirect = false`. The workspace itself answers `GET` and `HEAD` of `/` at `https://<workspace>.jailoc.local/` with `200 OK` and the body `OK`.
- The proxy refuses to run as root.
- With the listener broker (`jailoc proxy install`), the proxy serves the broker's `http_port` and `https_port` (80 and 443 by default); the broker binds the reserved ports as root. Without it, the proxy binds `127.0.0.1` on the same `http_port` (redirect) and `https_port` (HTTPS) as your user, so it needs ports your user can bind, such as `http_port = 8080` and `https_port = 8081`. It fails to start when it can't bind them. No forwards are needed; see [set up the host manually](../how-to/proxy-routes.md#set-up-the-host-manually).
- The proxy also answers DNS for `jailoc.local` and every name below it on `127.0.0.1:<dns_port>` (5399 by default), as your user. The resolution that [`jailoc proxy install`](#jailoc-proxy-install) sets up sends only `jailoc.local` queries there, so the names resolve while the background proxy runs. When the port is in use, the proxy warns and keeps serving HTTP and HTTPS.
- The ports are set in [`[proxy]`](configuration.md#proxy-ports). After changing `http_port`, `https_port` or `dns_port`, run `jailoc proxy install` again when the listener broker is installed, and restart the proxy with `jailoc proxy stop` and `jailoc proxy`.
- `jailoc up`, `jailoc restart`, `jailoc reload` and `jailoc down` start, update and stop the background proxy for the workspaces they handle. See the [proxy routes how-to](../how-to/proxy-routes.md).

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--foreground` | `-f` | `false` | Run the proxy in the foreground instead of the background. |
| `--listen ADDR` | | `127.0.0.1:<https_port>` | Loopback address of the standalone HTTPS listener, `host:port`. It overrides only the HTTPS bind address: `http_port` still sets the redirect listener, and `https_port` still sets the port in route URLs and the accepted origin. Port `0` picks a free port. Can't be combined with `--listener-broker`. |
| `--listener-broker` | | `false` | Serve through `jailoc-listener-broker` on `127.0.0.1` and `[::1]` at `http_port` and `https_port` instead of opening listeners. Only one proxy can attach to the broker at a time. |

#### `jailoc proxy install`

Set up the host once so browsers reach the proxy routes over HTTPS on `https_port` (443 by default) and plain HTTP on `http_port` (80 by default).

```text
jailoc proxy install [flags]
```

- Installs the `jailoc-listener-broker` embedded in jailoc as a root-owned service on `127.0.0.1` and `[::1]` at `http_port` and `https_port` (80 and 443 by default). The broker hands each connection to the proxy over a Unix socket, with no TCP hop. On macOS the binary is `/Library/PrivilegedHelperTools/jailoc-listener-broker`, run by the `cz.seznam.jailoc.listener-broker` LaunchDaemon. On Linux it is `/usr/local/libexec/jailoc-listener-broker`, run by the `jailoc-listener-broker.service` systemd unit.
- Sets up resolution of `jailoc.local` names once, in one of three modes. See [name resolution](../how-to/proxy-routes.md#name-resolution).
    - macOS: writes `/etc/resolver/jailoc.local` (`nameserver 127.0.0.1`, `port <dns_port>`) and flushes the DNS cache. The names reach the proxy's DNS responder.
    - Linux with systemd-resolved (every `nameserver` in `/etc/resolv.conf` is the stub `127.0.0.53`, with at least one, and an explicit `nsswitch.conf` `hosts` line contains `dns` or `resolve` and has no `mdns4_minimal [NOTFOUND=return]` before it): a `jailoc0` dummy link with address `169.254.53.53/32` and the interface alias `jailoc-proxy-dns`, managed by the root listener broker service. A `jailoc0` without that alias is never changed or removed. It routes only `~jailoc.local` to the responder and has `DefaultRoute=no`, so other lookups never reach jailoc.
    - Other Linux: syncs `/etc/hosts` so `<workspace>.jailoc.local` and `<route>.<workspace>.jailoc.local` resolve to loopback. jailoc owns only the block between `# BEGIN jailoc proxy hosts` and `# END jailoc proxy hosts`.
- Trusts the proxy CA certificate `ca.crt` in the system trust store (the keychain on macOS; the Debian, Fedora or Arch store on Linux) and in the NSS databases of Chrome, Chromium and Firefox. NSS databases need `certutil` on `PATH`; without it, import `ca.crt` into Firefox by hand.
- Lists the planned changes and asks once for confirmation before making them.
- Configures `jailoc up`, `jailoc restart` and `jailoc proxy` to attach to the listener broker by default.
- Running it again rewrites the broker service and the resolver file or link for the current `http_port`, `https_port` and `dns_port`, and replaces the trusted CA if `ca.crt` was regenerated. Run it after changing any of the three ports. With the `/etc/hosts` block it also updates the block to the current workspaces and proxy routes; with the resolver file or the `jailoc0` link, new workspaces and routes need no reinstall.
- Uses the `jailoc-listener-broker` embedded in release builds, or a `jailoc-listener-broker` binary next to `jailoc`. The embedded bytes are installed as they are, not read back from a cache copy.
- Imports `ca.crt` from a copy of the validated certificate and refuses a `ca.crt` with extra PEM data. A matching system store or NSS entry that `install.json` doesn't record is left as it is and not recorded.
| Flag | Short | Description |
|------|-------|-------------|
| `--yes` | `-y` | Accept every confirmation. |

#### `jailoc proxy uninstall`

Remove what `jailoc proxy install` added.

```text
jailoc proxy uninstall [flags]
```

- Stops the background proxy, then removes the listener broker service and binary, the name resolution that install set up (the `/etc/resolver/jailoc.local` file, the `jailoc0` link, or the jailoc block of `/etc/hosts`), and the CA certificate from the system trust store and the NSS databases.
- Lists the planned changes and asks once for confirmation before making them.
- Removes the service files only after launchd or systemd confirms the service is stopped or absent. If it can't, the command fails and keeps `install.json` and the installed files for a retry.
- Leaves a system store or NSS certificate that `install.json` doesn't record.
- Keeps the CA directory `~/.local/share/jailoc/proxy`.

| Flag | Short | Description |
|------|-------|-------------|
| `--yes` | `-y` | Accept every confirmation. |

#### `jailoc proxy status`

Show the background proxy and the host setup.

```text
jailoc proxy status
```

- Shows the running proxy, its listener and its route URLs.
- Checks the listener broker, the CA certificate and the name resolution. It reports the resolution mode (resolver file, `jailoc0` link or `/etc/hosts` block) and, in `/etc/hosts` mode, the entries of the configured workspaces and proxy routes.
- Reports the CA trust as `verified` (the Linux system store, confirmed by its certificate file) or `recorded by jailoc proxy install, not verified` (the macOS keychain and the NSS databases, which `install.json` records but status doesn't look into).

#### `jailoc proxy stop`

Stop the background proxy.

```text
jailoc proxy stop
```

- Closes every route and browser session of the proxy.
- Leaves the host setup of `jailoc proxy install` in place.

---

### `jailoc sessions`

List the agent sessions running in a workspace VM, or stop one.

```text
jailoc sessions [flags]
jailoc sessions stop ID [flags]
```

- Lists each session's ID, state (`attached` or `detached`), start time, directory and command, most recently attached first.
- `stop` ends the session's agent; an attached terminal is disconnected.
- Sessions end when the workspace VM stops.

---
### `jailoc config`

Print the resolved configuration of a workspace.

```text
jailoc config [workspace] [flags]
```

<a id="reads-the-configuration-file-resolves-defaults-agent-settings-and-expansions-for-the-selected-workspace-from-the-argument-workspace-or-the-current-working-directory-and-prints-the-effective-workspace-configuration-together-with-its-computed-paths-config-file-workspace-config-dir-workspace-cache-dir-vm-state-dir-and-profile-dir-secrets-are-listed-under-secrets-as-name-destination-from_source-reference-for-example-gh_token-env-from_env-host_github_token-npm_token-env-from_command-op-read-opdevnpmtoken-ttl-1h0m0s-or-db_cert-file-from_file-homeyouconfigdbpem-only-the-source-reference-is-printed-secret-values-are-never-read-commands-are-never-run"></a>

- Reads the configuration file and resolves `[defaults]`, agent settings and `~` expansions for the selected workspace (from the argument, `--workspace`, or the current working directory).
- Prints the effective workspace configuration together with its `Computed Paths`: `Config File`, `Workspace Config Dir`, `Workspace Cache Dir`, `VM State Dir`, and `Profile Dir`.
- Lists secrets under `Secrets:` as `NAME (<destination> from_<source> <reference>)`, for example `GH_TOKEN (env from_env HOST_GITHUB_TOKEN)`, `NPM_TOKEN (env from_command "op read op://dev/npm/token", ttl 1h0m0s)` or `db_cert (file from_file /home/you/.config/db.pem)`.
- Prints only the source reference: secret values are never read, commands are never run.

| Flag | Short | Description |
|------|-------|-------------|
| `--all` | `-A` | Show the resolved configuration of every configured workspace. |

---

### `jailoc add`

Add a directory to a workspace's `paths` list.

```text
jailoc add [path] [flags]
```

- Appends `path` (default: the current working directory) to `workspaces.<name>.paths` in the configuration file.
- The path must be one `paths` accepts: not a guest-internal directory, the home directory, the host root or a protected path such as `~/.ssh`; see the [configuration reference](configuration.md#paths).
- Secret sources of the target workspace are validated before the configuration changes.
- If the workspace VM is running, it is restarted so the new share takes effect.
- Without `--workspace`, the workspace is resolved from the path being added (longest prefix).
- If `--workspace` is set and the path is not under any configured path of that workspace, `jailoc add` returns an error.

---

### `jailoc setup`

Interactive onboarding and workspace setup wizard (`jailoc wizard` is an alias).

```text
jailoc setup [path] [flags]
jailoc wizard [path] [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--dry-run` | | Print the generated or updated `config.toml` without writing it. |
| `--yes` | `-y` | Accept the default answer to every question. Required when standard input is not a terminal. |

`jailoc setup` operates in two modes depending on the state of `config.toml`:

- **First-time onboarding** (when `config.toml` does not exist or still matches the unmodified default template): asks for `[defaults]` settings and configures the initial workspace for `path` (default: the current working directory). The settings are `agent`, model providers for OpenCode, OmO and pi (`agent_endpoints`), `git_config`, `ssh_auth_sock`, `gpg_agent`, network egress policy `dev-deps` vs `internet` plus optional extra hostnames/CIDRs, `enable_docker`, `cpu` and `memory`, followed by a review summary before writing `config.toml`.
- **Add-workspace mode** (when a customized `config.toml` already exists): asks for a workspace name (default: sanitized basename of `path` or `--workspace`), workspace directory path, optional agent override, Docker inside the VM, workspace network rules, and model providers when `agent_endpoints` is needed, then shows a review summary and patches `[workspaces.<name>]` while preserving existing comments in `config.toml`. Answering `inherit` removes the workspace's own `agent`, `enable_docker` or `network.rules`.
- Interactive prompts run inline in the terminal (`Shift+Tab` moves back to previous fields or steps). Setting `ACCESSIBLE=1` or `TERM=dumb` switches to accessible plain-text prompts.
- A workspace directory that `paths` rejects, such as `/`, the home directory or `~/.ssh`, is refused; see [`paths`](configuration.md#paths).
- When standard input and standard output are terminals and `config.toml` is missing or unmodified default, running `jailoc` or `jailoc up` offers to run `jailoc setup` first.
- `jailoc up <workspace>` uses `<workspace>` as the default workspace name, and the command then starts the workspace the wizard created.

---

### `jailoc migrate`

Update an existing configuration to the current format.

```text
jailoc migrate [flags]
```

| Flag | Short | Description |
|------|-------|-------------|
| `--dry-run` | | Print the planned changes and the resulting `config.toml` without changing anything. |
| `--yes` | `-y` | Accept the default answer to every question. Required when standard input is not a terminal. |

When no scope sets `network.agent_endpoints`, `jailoc migrate` asks which model providers OpenCode and OmO may reach (all selected by default; `--yes` takes all) and adds their endpoints to `[defaults.network]` (when the default agent is one of them) and to each OpenCode or OmO workspace that needs other endpoints; see [`rule=agent`](configuration.md#ruleagent).

`jailoc migrate` asks for optional `internal_zones` (comma- or whitespace-separated DNS zones) when no non-empty `internal_zones` exists in `[defaults]` or any workspace and explicit `allow` rules include hostnames, including wildcard hostnames. The answer is stored in `defaults.network.internal_zones` and applies to every workspace. A blank answer leaves the zones unset; `--yes` skips the question. `--dry-run` asks the question and previews the result without writing it. Names in a zone and its subdomains may resolve to private addresses, but a zone alone grants no access; see [Internal zones](configuration.md#internal-zones).

For configuration changes, data transfer and migration troubleshooting, see [Upgrade an existing installation](../how-to/migrate-from-v1.md).

---

### `jailoc self-update`

Replace the running `jailoc` binary with a release from GitHub.

```text
jailoc self-update [flags]
```

| Flag | Description |
|------|-------------|
| `--check` | Report the release that would be installed and the installation type. Installs nothing. |
| `--version <tag>` | Install the given release tag, including a prerelease or an older release. Bypasses the 24-hour cooldown. |
| `--no-cooldown` | Install the most recent stable release even if it was published less than 24 hours ago. |
| `--force` | Skip the development-build and Homebrew guards. Does not skip verification and does not override the Nix guard. |

Without flags, `jailoc self-update` installs the highest stable release that was published at least 24 hours ago. When a newer stable release is still inside the 24-hour window, the command prints a notice and does not install it. The cooldown delays adoption of a new release; it is not evidence that the release is safe.

**Installation guards.** The command resolves the path of the running executable with symlinks evaluated (the `jl` alias resolves to `jailoc`), and acts on the resolved file:

| Installation | Behavior |
|--------------|----------|
| Path under `/nix/store` | Never written, not even with `--force`. Update through Nix. |
| Homebrew | Refused; run `brew upgrade --cask jailoc`. `--force` skips the guard. |
| Development build (`dev` or `(devel)`) | Refused; pass `--force` or `--version`. |

`--check` reports these installations without writing the executable. It can still write the update-check state file.

**Verification.** Before installing, the command:

1. Requires the archive's SHA-256 in `checksums.txt` to match the asset digest that the GitHub API reports.
2. Looks up that digest's attestation through the GitHub API and requires the exact subject and release workflow metadata to match.
3. Downloads the archive with a size limit and checks its SHA-256 before decompressing it.
4. Runs `gh attestation verify` when `gh` is installed. This checks the signature, timestamp, repository and release workflow cryptographically. Any failure stops installation, including an unsupported `gh` version. Without `gh`, the command warns that the signature was not verified locally.
5. Extracts only the exact `jailoc` file after the preceding checks pass.

The attestation metadata from the GitHub API is what GitHub reports over HTTPS. It is not an independent cryptographic verification; without `gh`, the install relies on trust in GitHub and the TLS connection.

**Replacement.** The new binary is written to a temporary file next to the executable with mode `0755`, synced to disk, and, on macOS, stripped of the `com.apple.quarantine` attribute. It then replaces the executable by rename, which gives the path a fresh inode. The `jl` alias is not rewritten.

!!! note "Running workspaces"
    Running workspace VMs keep using the guest, network broker and supervisor of the old version until you run `jailoc restart <workspace>`.

`jailoc self-update` never runs automatically, and the update notifier does not run during it.

---

### `jailoc completion`

Generate a shell completion script.

```text
jailoc completion bash|fish|powershell|zsh
```

---

## Update Checks

jailoc checks GitHub Releases for newer versions when a command runs. The check runs in the background and does not block the command.

- **Cache**: the HTTP response is cached for 24 hours. The cache stores the candidate releases with their publication timestamps, and jailoc evaluates the cooldown locally on each run. A state file in an older format is discarded and fetched again.
- **Notice**: when a stable release at least 24 hours old is newer than the running version, a notice is printed to stderr. A newer release inside the 24-hour window produces no update notice, and a later run reports it once it ages out. The check runs only when stderr is a TTY; otherwise it is skipped entirely and nothing is printed.
- **Color**: respects `--no-color`.
- **Install**: the notice does not install anything; run [`jailoc self-update`](#jailoc-self-update).

Update checks are skipped when:

- the build version is `dev` or `(devel)` (local `go build` without release ldflags),
- the `CI` environment variable is set to any non-empty value,
- the `JAILOC_NO_UPDATE_NOTIFIER` environment variable is set to any non-empty value,
- the command is `jailoc self-update`.

| Variable | Default | Description |
|----------|---------|-------------|
| `JAILOC_NO_UPDATE_NOTIFIER` | (unset) | Set to any non-empty value to disable update checks. |
