package cmd

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/embed"
	"github.com/seznam/jailoc/internal/workspace"
)

// approveJobReadsEnv is the workspace env entry that turns on the Claude Code
// PermissionRequest hook approving read-only inspections of the job directory.
const approveJobReadsEnv = "JAILOC_CLAUDE_APPROVE_JOB_READS"

// claudeFiles returns the plugin files of Claude Code: the status line script
// and the settings file passed with --settings. The job-approval hook is part
// of them only when the workspace opts in and runs in bypassPermissions mode.
func claudeFiles(ws *workspace.Resolved) (map[string][]byte, error) {
	files := map[string][]byte{"statusline.mjs": embed.StatusLineJS()}
	settings := map[string]any{"statusLine": statusLine("claude")}
	if approvesJobReads(ws) {
		files["job-approval.mjs"] = embed.JobApprovalJS()
		settings["hooks"] = map[string]any{"PermissionRequest": []any{map[string]any{
			"matcher": "Bash",
			"hooks":   []any{map[string]string{"type": "command", "command": "node " + agent.PluginDir + "/job-approval.mjs"}},
		}}}
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return nil, fmt.Errorf("encode claude settings: %w", err)
	}
	files["claude-settings.json"] = data
	return files, nil
}

// approvesJobReads reports whether the workspace sets approveJobReadsEnv to 1
// and its default arguments start Claude Code in bypassPermissions mode, the
// only mode in which the hook approves anything.
func approvesJobReads(ws *workspace.Resolved) bool {
	if !slices.Contains(ws.Env, approveJobReadsEnv+"=1") {
		return false
	}
	args := ws.Agent.DefaultArgs
	if slices.Contains(args, "--dangerously-skip-permissions") || slices.Contains(args, "--permission-mode=bypassPermissions") {
		return true
	}
	i := slices.Index(args, "--permission-mode")
	return i >= 0 && i+1 < len(args) && args[i+1] == "bypassPermissions"
}
