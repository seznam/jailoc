# How to use the workspace indicator

The workspace indicator shows `🔒 jailoc / <name>` in the agent's interface, so you can tell a jailoc session from one on the host. Every built-in agent except Mistral Vibe and Freehand shows it:

| Agent | Where it shows | How jailoc loads it |
|-------|----------------|---------------------|
| OpenCode 1 (`opencode1`) | Sidebar | TUI plugin listed in the TUI config that `OPENCODE_TUI_CONFIG` points at |
| OpenCode 2 (`opencode`, `opencode2`) | Sidebar, inside a session | TUI plugin listed in `OPENCODE_CLI_CONFIG_CONTENT` |
| Claude Code (`claude`) | Status line | `--settings /etc/jailoc-tui-plugin/claude-settings.json` |
| GitHub Copilot CLI (`copilot`) | Status line | `statusLine` in `~/.copilot/settings.json` |
| OmO (`omo`) | Footer status | `--extension /etc/jailoc-tui-plugin/pi.js` |
| pi (`pi`) | Footer status | `--extension /etc/jailoc-tui-plugin/pi.js` |
| Antigravity CLI (`agy`) | Status line | `statusLine` in `~/.gemini/antigravity-cli/settings.json` |

Mistral Vibe (`vibe`) and Freehand (`freehand`) have no status line or extension that jailoc can load, so their sessions show no indicator.

## Load the indicator

The indicator is bundled with jailoc and needs no configuration. At `jailoc up`, jailoc writes the agent's indicator files to its cache directory and shares them read-only into the VM at `/etc/jailoc-tui-plugin`. Where you have your own configuration, it interacts like this:

- **OpenCode 2**: `OPENCODE_CLI_CONFIG_CONTENT` lists the plugins of `cli.json` in your OpenCode config directory (or of `tui.json` when there's no `cli.json`) followed by the jailoc plugin. The list replaces the plugins of `cli.json`; its other settings still apply. Both files may contain comments and trailing commas. jailoc reads the file when the VM starts, so run `jailoc restart <name>` after changing the plugins; `jailoc reload` reports the change but doesn't apply it. If the file can't be parsed, jailoc warns and doesn't load its plugin, leaving your configuration as it is.
- **Claude Code**: the `--settings` file replaces the status line of your settings. The jailoc status line runs the `statusLine` command of your settings (`.claude/settings.local.json` or `.claude/settings.json` in the project, then `settings.json` in the Claude config directory) and puts the workspace before its first line. The status line is a Node.js script, so it needs `node` on `PATH`.
- **GitHub Copilot CLI**: Copilot reads a status line only from its user settings, so jailoc adds a `printf` status line to `settings.json` in the agent's persistent state directory when the file sets none. If you set your own `statusLine` there, jailoc leaves it alone and Copilot shows yours instead; it only replaces the Node.js status line of an older jailoc. jailoc doesn't touch the file when you mount `~/.copilot` from the host.
- **Antigravity CLI**: the same as GitHub Copilot CLI, with `antigravity-cli/settings.json` in the agent's state directory (`~/.gemini`). `/statusline <command>` sets your own status line there, and `/statusline delete` removes it, so jailoc adds its own again at the next start.

## Get notifications from OpenCode

The OpenCode 1 and OpenCode 2 plugins also report when the agent finishes or needs input, and jailoc turns the reports into [session notifications](sessions.md#get-notified-when-the-agent-needs-you). The reports are private terminal sequences that jailoc removes from the session output, so they never reach your terminal as they are. Subagent sessions don't report. Claude Code, GitHub Copilot CLI, OmO, pi, Antigravity CLI, Mistral Vibe and Freehand don't report either, so jailoc sends no notifications for them.

| Report | OpenCode 1 | OpenCode 2 |
|---|---|---|
| Finished | A top-level session's turn ends with a completed reply, without an error or an abort | A top-level session's run succeeds; while its subagents still run, the report waits for them, at most 3 seconds after the last one ends |
| Needs input | A top-level session asks for a permission or asks a question | A top-level session asks for a permission or opens a form |

When OpenCode is configured to show notifications itself, the plugin reports nothing, so you don't get both:

- **OpenCode 1**: `attention.enabled` and `attention.notifications` in the TUI configuration, with the built-in `internal:notifications` plugin active.
- **OpenCode 2**: `attention.notifications = true` in `cli.json` or `OPENCODE_CLI_CONFIG_CONTENT`, with the built-in `opencode.notifications` plugin enabled. When there's no `cli.json`, OpenCode 2 takes `attention`, `plugin` and `plugin_enabled` from `tui.json`, and so does the plugin. A `tui.json` without `attention.notifications = true` leaves OpenCode 2's notifications off.

OpenCode's own notifications follow OpenCode's settings, not jailoc's focus gate, text or interval. Turn OpenCode's off to get jailoc's.

## Update the indicator

The indicator files, including the notification reports, are written at `jailoc up`. After upgrading jailoc, restart the workspace:

```bash
jailoc restart <name>
```

## Fix a missing indicator

### The agent doesn't show the workspace

Check the environment inside a session:

```bash
env | grep -E 'JAILOC|OPENCODE_TUI_CONFIG|OPENCODE_CLI_CONFIG_CONTENT'
```

You should see:

- `JAILOC=1` and `JAILOC_WORKSPACE=<name>`; the OpenCode plugins and the pi extension (also used by OmO) render nothing without `JAILOC`;
- OpenCode 1: `OPENCODE_TUI_CONFIG=/etc/jailoc-cache/tui-container.json`;
- OpenCode 2: `OPENCODE_CLI_CONFIG_CONTENT` with `file:///etc/jailoc-tui-plugin` among its `plugins`. OpenCode 2 shows the sidebar inside a session, not on the home screen.

Claude Code shows no status line until you trust the workspace folder, or when your settings set `disableAllHooks`.

### The indicator files are missing

Check that the indicator directory is visible in the VM:

```bash
ls /etc/jailoc-tui-plugin/
```

If it's empty or missing, run `jailoc restart <name>`. See [Troubleshooting](troubleshooting.md) for other session problems.
