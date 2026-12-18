# How to keep services running in the VM

A service is a program the workspace VM starts on its own and keeps running, such as a dev server, a database or a remote IDE server. You don't start it from a session, and it doesn't stop when you detach or close your terminal. When it exits or crashes, the VM starts it again.

For every field and limit, see [`services`](../reference/configuration.md#services).

## Define a service

Add a `[[workspaces.<name>.services]]` table for each service:

```toml
[workspaces.myproject]
paths = ["~/projects/myproject"]

[[workspaces.myproject.services]]
name = "web"
command = ["npm", "run", "dev", "--", "--host", "0.0.0.0", "--port", "3000"]
```

- `name` identifies the service in logs. Use lowercase letters, digits and dashes.
- `command` is the program and its arguments as a list. It is not run through a shell, so pipes, `&&` and `$VARIABLES` don't work. Wrap them in `["sh", "-c", "…"]` if you need them.

Start or restart the workspace:

```bash
jailoc restart myproject
```

The service runs like a new agent session:

- as the agent user, in the first `paths` entry (or `/home/agent` without paths),
- with the session environment, including `env`, `env_file` and [secrets](secrets.md),
- with the programs of the workspace image on `PATH`. Install the program in a [custom image](custom-images.md) if the base image lacks it.

The VM starts services once the secrets have arrived, a moment after the VM boots.

!!! warning
    The command must stay in the foreground. A program that forks into the background and exits (a daemon mode, `nohup … &`, a wrapper script that starts the real server and returns) looks like a crash: the VM ends what it left running and starts the command again and again. Use the program's foreground mode, for example `orca-ide serve` rather than a script that runs it in the background.

## Reach the service from the host

A service listens inside the VM, which the host cannot reach by default. Make it reachable in one of two ways:

- Publish its port on host `127.0.0.1` with [`ports`](workspace-configuration.md#publish-ports):

    ```toml
    [workspaces.myproject]
    ports = [3000]
    ```

- Serve it to a host browser over HTTPS with a [proxy route](proxy-routes.md).

Let the service listen on `0.0.0.0` or `127.0.0.1` in the VM; both are reachable through `ports`.

## Check that it runs

`jailoc logs` shows when each service started and exited:

```bash
jailoc logs myproject | grep service
```

```text
level=INFO msg="service started" service=web pid=268 log=/var/log/jailoc-service-web.log
level=WARN msg="service exited" service=web pid=268 ran=3s log=/var/log/jailoc-service-web.log
level=INFO msg="service started" service=web pid=301 log=/var/log/jailoc-service-web.log
```

The output of the service itself (standard output and standard error) is in a log file inside the VM:

```bash
jailoc exec -w myproject -- tail -f /var/log/jailoc-service-web.log
```

The log keeps about the last 2 MiB: at 1 MiB it moves to `/var/log/jailoc-service-web.log.1` and starts afresh.

Services are not sessions, so `jailoc sessions` doesn't list them and `jailoc --attach` can't reach them.

## Restart after a crash

When a service exits, for any reason, the VM ends any processes it left running and starts it again after 1 second. If it keeps exiting within a minute of starting, the wait doubles each time, up to 30 seconds, so a broken service doesn't spin the CPU. Once it runs for a minute, the wait goes back to 1 second.

To restart a service by hand, end its process; the VM starts it again:

```bash
jailoc exec -w myproject -- pkill -f "npm run dev"
```

## Change, add or remove services

Edit the configuration and reload:

```bash
jailoc reload myproject
```

| Change | Effect |
|--------|--------|
| A new service | Starts |
| A removed service | Stops |
| A changed `command` | Restarts |
| An unchanged service | Keeps running |

A running service keeps the environment it started with. Changes to `env`, `env_file` and secrets reach it when it next starts: after a crash, a change to its `command` or `jailoc restart`.

`jailoc down` and `jailoc restart` stop every service. A stopped service gets `SIGTERM` and, if it is still running after 5 seconds, `SIGKILL`.

Stopping or restarting a service ends every process it started, also background processes in a session of their own, such as children a Node launcher starts with `detached: true`. A process left behind can't keep a port the restarted service needs.

## Keep the service's state across restarts

Most of the VM starts fresh on every `jailoc restart`. Only these survive:

- the files under your workspace `paths` and `mounts`,
- `~/.cache` (`/home/agent/.cache`),
- the coding agent's own state directories.

A service that stores data elsewhere in `/home/agent`, such as a database, an identity key or a login, loses it on restart. Point its data directory into `~/.cache`, usually with an environment variable or a flag. Set the variable in the workspace image (`ENV` in the Dockerfile) or in the workspace `env`:

```toml
[workspaces.myproject]
env = ["PGDATA=/home/agent/.cache/postgres"]
```

## Example: run an Orca server

[Orca](https://orca.dev/) can run its agents on a headless server and show them in the Orca desktop app. With the server as a service, the agents run in the workspace VM and the desktop app on the host connects to it.

1. Install the server in the workspace image. Add to the workspace Dockerfile, with the version and the SHA-256 sums from `orca-server-sha256sums.txt` of an [Orca release](https://github.com/stablyai/orca/releases):

    ```dockerfile
    ARG ORCA_VERSION=1.4.311
    ARG ORCA_SHA256_ARM64=<sha256 of orca-server-linux-arm64.tar.gz>
    ARG ORCA_SHA256_X64=<sha256 of orca-server-linux-x64.tar.gz>

    RUN set -eu; \
        case "$(uname -m)" in \
          aarch64) arch=arm64; sha=${ORCA_SHA256_ARM64} ;; \
          x86_64)  arch=x64;   sha=${ORCA_SHA256_X64} ;; \
        esac; \
        curl -fsSL -o /tmp/orca.tar.gz \
          "https://github.com/stablyai/orca/releases/download/v${ORCA_VERSION}/orca-server-linux-${arch}.tar.gz"; \
        echo "${sha}  /tmp/orca.tar.gz" | sha256sum -c -; \
        mkdir -p /opt/orca-server; \
        tar -xzf /tmp/orca.tar.gz -C /opt/orca-server --strip-components=1; \
        rm /tmp/orca.tar.gz; \
        ln -s /opt/orca-server/bin/orca-ide /usr/local/bin/orca-ide

    # Keep the server's identity and settings across VM restarts.
    ENV ORCA_USER_DATA=/home/agent/.cache/orca/orcad \
        ORCA_USER_DATA_PATH=/home/agent/.cache/orca/profile
    ```

    Without the two variables the server gets a new identity on every restart, and the desktop app refuses to connect to it.

2. Run the server as a service and publish its port:

    ```toml
    [workspaces.myproject]
    ports = [6769]

    [[workspaces.myproject.services]]
    name = "orca"
    command = ["orca-ide", "serve", "--port", "6769", "--bind", "0.0.0.0", "--pairing-address", "127.0.0.1"]
    ```

    Use a port other than 6768, the default of the Orca desktop app on the host, and a different port for each workspace that runs a server.

3. Start the workspace and find the pairing link:

    ```bash
    jailoc restart myproject
    jailoc exec -w myproject -- grep "Pairing URL" /var/log/jailoc-service-orca.log
    ```

    The link grants access to the server; don't share it.

4. In the Orca desktop app, open **Settings → Remote Orca Servers → Add server** and paste the link.

5. In **Settings → General → Workspace directory**, select the server under **Apply to** and enter the absolute path of a directory under the workspace `paths`, such as `/Users/you/projects/.orca-worktrees`. Otherwise Orca creates worktrees in the VM's home, where they are lost on restart and invisible on the host.

The agents Orca starts run in the VM, so log in to them there, for example with `jailoc shell myproject`. On `jailoc restart` the desktop app loses the connection briefly and reconnects on its own.

## Troubleshoot a service

**It restarts again and again.** Read its log:

```bash
jailoc exec -w myproject -- tail -50 /var/log/jailoc-service-web.log
```

- `jailoc-guest: run web-server: exec: "web-server": executable file not found in $PATH`: the program isn't in the workspace image, or not on `PATH`. Install it in the image or use its absolute path in `command`.
- The log shows a normal start and nothing else: the program goes into the background and exits. Run it in the foreground (see the warning in [Define a service](#define-a-service)).
- `address already in use`: another service or a session already listens on that port.

**It doesn't start at all.** `jailoc logs myproject | grep service` shows nothing:

- The VM was started by a jailoc release without services. `jailoc reload` lists `services` among the changes that need a restart; run `jailoc restart myproject`.
- The `services` tables belong to another workspace. Check the name in `[[workspaces.<name>.services]]`.

**It works but loses its data on restart.** Move its data into `~/.cache`; see [Keep the service's state across restarts](#keep-the-services-state-across-restarts).
