# How to choose a coding agent

Each workspace runs one coding agent: OpenCode by default, or Claude Code, GitHub Copilot CLI, OmO, pi, Antigravity CLI, Mistral Vibe or Freehand. jailoc installs the agent into the workspace image and starts it with its unattended-mode flags by default, because the VM is the security boundary. [`default_args`](#change-the-default-arguments) changes them.

## Select the agent

Set `agent` on the workspace, or in `[defaults]` for every workspace, then start the workspace and open a session:

```toml
[workspaces.my-project]
paths = ["~/projects/my-project"]
agent = "claude"
```

```bash
jailoc up my-project
jailoc -w my-project
```

Values: `opencode`, `opencode1`, `opencode2`, `claude`, `copilot`, `omo`, `pi`, `agy`, `vibe`, `freehand`. To switch the agent of a running workspace, change `agent` and run `jailoc restart my-project`; sessions fail with a hint to restart until you do.

`opencode` is an alias of `opencode2`, OpenCode 2. `opencode1` runs OpenCode 1 (`opencode-ai`). The two keep their sessions apart: OpenCode 2 doesn't see the sessions of OpenCode 1, and switching back and forth doesn't mix their databases. Both get a read-only copy of the same `~/.config/opencode`. To keep using OpenCode 1 and its existing sessions:

```toml
[defaults]
agent = "opencode1"
```

## Run several agents on one project

Configure one workspace per agent with the same path. Each workspace boots its own VM; in that directory, pick the workspace with `-w`:

```toml
[workspaces.my-project]
paths = ["~/projects/my-project"]

[workspaces.my-project-claude]
paths = ["~/projects/my-project"]
agent = "claude"
```

```bash
jailoc -w my-project-claude
```

## Log in

The agent's state directory (for example `~/.claude` for Claude Code) persists across restarts, so log in once inside a session. Alternatively, provide an API token as an [env secret](secrets.md), for example:

```toml
[workspaces.my-project-claude.secrets.env.ANTHROPIC_API_KEY]
from_command = "security find-generic-password -s anthropic -w"
```

- **GitHub Copilot CLI** (`copilot`) signs in with a device code in the terminal. With no keyring in the VM, jailoc sets `storeTokenPlaintext` in `~/.copilot/settings.json` so Copilot keeps the token in `~/.copilot/config.json`. You can also pass `COPILOT_GITHUB_TOKEN` (or `GH_TOKEN`) as an env secret.
- **pi** (`pi`) logs in with `/login`. With no browser in the VM, open the printed URL on the host and paste the redirect URL back into pi for Claude Pro/Max and ChatGPT; GitHub Copilot uses a device code. pi keeps the credentials in `~/.pi/agent/auth.json`, its state directory. API keys such as `ANTHROPIC_API_KEY` work as env secrets. pi runs with `PI_OFFLINE=1`: it uses the model list it ships and skips the version check and automatic package installs and updates. `pi install` still works and keeps packages in `~/.pi/agent`. Extensions and skills in `~/.pi/agent` on the host are copied in by `import_agent_config`.
- **Antigravity CLI** (`agy`) prints a sign-in URL and reads the code back in the terminal, so the login works without a browser in the VM. With no keyring in the VM, it keeps the token in a file in `~/.gemini`, its state directory.
- **Mistral Vibe** (`vibe`) signs in to Mistral AI Studio on first start: open the printed URL on the host, and Vibe picks up the key once you approve it. With no keyring in the VM, it keeps the key in `~/.vibe/.env`, its state directory. You can also pass `MISTRAL_API_KEY` as an env secret, which skips the sign-in. Vibe runs with update checks and telemetry off.
- **Freehand** (`freehand`) logs in with `freehand login` in a session: `freehand login` for ChatGPT, which jailoc opens in the host browser, `freehand login anthropic` or `freehand login openai` for an API key, and `freehand login copilot` for GitHub Copilot with a device code. Since 0.1.4, `freehand login copilot` first asks whether the GitHub sign-in may be kept in a file, because the VM has no keyring: agree at the prompt, or pass `--allow-plaintext` to agree in advance. Until you agree, Freehand requests nothing from GitHub. It keeps the credentials in `~/.freehand/auth.json`, its state directory, and the Copilot login in `~/.freehand/copilot-sdk`; jailoc sets `storeTokenPlaintext` in `~/.freehand/copilot-sdk/settings.json` because the VM has no keyring. `OPENAI_API_KEY` and `ANTHROPIC_API_KEY` work as env secrets. The GitHub Copilot runtime is installed with Freehand, so Freehand never downloads it in the VM.

`jailoc down --purge` deletes the state, including logins (not a named profile, below).

## Share or discard agent state

By default each workspace keeps its own agent state. To reuse logins and sessions across workspaces, name a [profile](../reference/configuration.md#agent-profiles); to start clean every time, set `profile = false`:

```toml
[defaults.agents.claude]
profile = "work"

[workspaces.scratch.agents.claude]
profile = false
```

A named profile lives in `~/.local/share/jailoc/profiles/<name>`, survives `jailoc down --purge`, and is used by one running workspace at a time: stop the other workspace before starting one with the same profile. A custom agent does not inherit `profile` from the agent it is derived from.

!!! warning
    A profile carries the harness's hooks, plugins and MCP server settings along with the login, so an agent in one workspace can change what runs in every other workspace on the same profile. Share a profile only between workspaces you trust equally.

## Mount agent configuration

[`agents.<name>.mounts`](../reference/configuration.md#agent-mounts) adds mounts only while that agent is selected, for example a separate OpenCode configuration for a custom agent. An entry with an empty host, such as `":/home/agent/.agents"`, removes a built-in mount:

```toml
[defaults.agents.opencode-legacy]
from = "opencode"
mounts = ["~/.config/opencode-legacy:/home/agent/.config/opencode"]
```

## Use your host agent configuration

jailoc copies the agent's configuration from the host into the VM read-only when the VM starts and on `jailoc reload`, so an agent in the VM can't change what runs on the host or in other workspaces. [`import_agent_config`](../reference/configuration.md#import_agent_config) lists the files copied for each agent. Change the configuration on the host, then run `jailoc reload <name>`.

OpenCode doesn't install plugins into the read-only copy, and `node_modules` isn't copied. Plugins listed in `plugin` install into `~/.cache`; install the packages a local plugin imports in the image. Of `~/.config/opencode`, jailoc copies only the configuration, instructions and the agent, command, mode, plugin, tool, skill and theme directories ([OpenCode entries](../reference/configuration.md#opencode-entries)).

To copy less, list what to copy with the agent's `import_config`. Each entry names a path from the agent's list or a path inside it:

```toml
[defaults.agents.opencode]
import_config = ["~/.config/opencode/AGENTS.md", "~/.config/opencode/skills"]

[defaults.agents.claude]
import_config = ["~/.claude/*.md", "~/.claude/skills"]
```

To copy a file the list leaves out, such as a plugin's configuration, add it with `import_config_extra`, which keeps the rest of the list:

```toml
[defaults.agents.opencode]
import_config_extra = ["~/.config/opencode/dcp.jsonc"]
```

Files that the copied configuration names are copied without an entry: OpenCode `instructions` written `~/...` and `{file:...}` prompts, Claude Code `@path` imports, Antigravity CLI `@[label](path)` includes, OmO `file://` prompts and the hook scripts of Claude Code, Copilot CLI and Mistral Vibe when the command is the script path alone. `jailoc up` prints them and warns about the paths it does not follow, such as absolute paths. Write those paths as `~/...` or relative to the file, so the agent finds them in the VM. Skill directories listed in OpenCode `skills` are not followed: copy them with `snapshots` or share them with `paths`. [Named files](../reference/configuration.md#named-files) lists what jailoc follows.

Leave out one copy with an empty-host snapshot, or all of them with `import_agent_config`:

```toml
[defaults]
snapshots = [":/home/agent/.claude/settings.json"]

[workspaces.scratch]
import_agent_config = false
```

If Claude Code can't save changes to `~/.claude/settings.json`, check whether jailoc imports that file. The imported copy is read-only. Exclude it with the empty-host snapshot above and run `jailoc reload` to use the VM's writable settings instead.

## Fix a secret found in the agent configuration

jailoc checks the copied configuration for secrets, such as a literal API key in `opencode.json` or a token in `settings.json`. When it finds one, `jailoc up` and `jailoc reload` fail and print each finding as `file:line` with the ways to fix it. The usual fix moves the key into a jailoc secret and references it from the file:

```toml
[workspaces.my-project.secrets.env.ANTHROPIC_API_KEY]
from_command = "pass show anthropic"
```

```json
{ "provider": { "anthropic": { "options": { "apiKey": "{env:ANTHROPIC_API_KEY}" } } } }
```

When jailoc copies the file because another file names it, the finding says which, and you can remove the reference there. Instead, you can leave the file out with `import_config`, or copy it anyway with a [`snapshots`](../reference/configuration.md#snapshots) entry, which jailoc does not check, when the value is not a secret. [Secret check](../reference/configuration.md#secret-check) lists what counts as a secret.

## Let the agent change the host configuration

To let the agent change the host configuration, mount it read-write; the mount replaces the copy:

```toml
[defaults.agents.opencode]
mounts = ["~/.config/opencode:/home/agent/.config/opencode:rw"]
```

!!! warning
    Every workspace using the mount, and the host, then run what the agent writes there.

## Use agent configuration from a dotfiles repository

To give the agent instructions, settings or plugins kept in a dotfiles checkout instead of its usual configuration directory, mount the directory read-only and point the agent at it with `args`. For Claude Code:

```toml
[defaults]
snapshots = ["~/dotfiles/claude/settings.json:/home/agent/.claude/settings.json"]

[defaults.agents.claude]
mounts = ["~/dotfiles/claude:/home/agent/.claude-dotfiles:ro"]
args = [
  "--append-system-prompt-file", "/home/agent/.claude-dotfiles/system-prompt.md",
  "--plugin-dir", "/home/agent/.claude-dotfiles/plugin",
]
```

The mount is live: edits on the host apply to the next session without `jailoc reload`. A missing host directory of a read-only mount fails `jailoc up`, so a wrong path is reported instead of sharing an empty directory.

!!! warning
    Don't pass `--settings` in `args`: jailoc already passes `--settings` with its own file (the workspace indicator), and a second `--settings` replaces it instead of merging with it. Snapshot the settings file to `/home/agent/.claude/settings.json` instead, as above. The snapshot replaces the copy of your host `~/.claude/settings.json` that `import_agent_config` makes, and a change to the file needs `jailoc reload`.

A symlink inside a path or mount that points outside every share or snapshot is dangling in the VM; `jailoc up` warns about it. Snapshot its target at the path the link names, or mount the directory that contains the target at the matching directory in the VM; mounts share directories only.

## Pass extra arguments

`args` is appended to every session command line:

```toml
[workspaces.my-project-claude.agents.claude]
args = ["--model", "sonnet"]
```

## Change the default arguments

Each agent starts with built-in `default_args`, such as `--dangerously-skip-permissions` for Claude Code. Set `default_args` to replace them, or `default_args = []` to start the agent without them. To keep Claude Code's own permission prompts and start in plan mode:

```toml
[workspaces.my-project-claude.agents.claude]
default_args = []
args = ["--permission-mode", "plan"]
```

To replace the defaults with another list, for example to start Claude Code in plan mode everywhere without needing `args`:

```toml
[defaults.agents.claude]
default_args = ["--permission-mode", "plan"]
```

Set it in `[workspaces.<ws>.agents.<name>]` for one workspace, or in `[defaults.agents.<name>]` for all. `opencode` and `opencode2` are separate tables. Arguments of `args` follow `default_args` on the command line, and each list is inherited on its own.

`default_args = []` and `args = []` differ: `default_args = []` removes the built-in defaults, while `args = []` only clears extra arguments and leaves the built-in defaults in place.

New, resumed and continued sessions use the current configuration. A session that's already running is unchanged. No `jailoc restart` is needed.

Claude Code also receives `IS_SANDBOX=1` in the workspace VM, declaring the existing isolation for its root `bypassPermissions` guard; the separate `CLAUDE_CODE_SANDBOXED=1` marker suppresses directory-trust prompts. Standard jailoc sessions run as the non-root `agent` user, and neither marker creates isolation or changes the host environment. Restart an already-running workspace with `jailoc restart <name>` to pick up built-in environment changes.

!!! warning
    `default_args` is not an access control. Imported agent settings or explicit `args` can still enable a permission bypass. The VM stays the security boundary.

## Use another version

jailoc pins the version of each agent. To install another one, set `version`:

```toml
[defaults.agents.claude]
version = "2.1.400"
```

The next `jailoc up` or `jailoc restart` builds the agent layer with that version. Use an exact version: the layer is rebuilt only when the version changes, so `latest` is rejected.

Antigravity CLI is installed from its GitHub release rather than npm. For a version other than the pinned one, jailoc reads the asset checksums from the GitHub API on every `jailoc up` and `jailoc restart`, and the download is checked against them.

Mistral Vibe and Freehand are installed from PyPI with a pinned, checksum-verified [uv](https://docs.astral.sh/uv/), each on a Python that uv downloads, checks and manages: 3.14 for Vibe and 3.12 for Freehand (`freehand-ai`, with the `copilot` extra). Neither needs a Python in the base image. The dependencies of both are limited to releases published before the agent version, so a rebuild resolves the same versions; for a version other than the pinned one, jailoc reads its upload time from the PyPI API on every `jailoc up` and `jailoc restart`.

## Define a custom agent

A [custom agent](../reference/configuration.md#custom-agents) is a built-in agent under another name with its own settings, for example a model preset or a version you want to try next to the pinned one. Settings it doesn't set come from the agent it is derived from: here `claude-opus` installs the same Claude Code version as `claude`.

```toml
[defaults.agents.claude-opus]
from = "claude"
args = ["--model", "opus"]

[workspaces.my-project-opus]
paths = ["~/projects/my-project"]
agent = "claude-opus"
```

## Install the agent yourself

To provide the agent from your own overlay Dockerfile, for example a build of your own, turn off the built-in installation. The binary (`claude`) must be on `PATH` in the image; an image used directly with `image` never gets the agent installed by jailoc and must contain it.

```toml
[workspaces.my-project-claude]
paths = ["~/projects/my-project"]
agent = "claude"
dockerfile = "~/.config/jailoc/images/my-project/agent.Dockerfile"

[workspaces.my-project-claude.agents.claude]
install = false
```
