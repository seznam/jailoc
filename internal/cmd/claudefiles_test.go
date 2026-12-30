package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/embed"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestClaudeFilesJobApproval(t *testing.T) {
	t.Parallel()

	const hooks = `{"hooks":{"PermissionRequest":[{"hooks":[{"command":"node /etc/jailoc-tui-plugin/job-approval.mjs","type":"command"}],"matcher":"Bash"}]},"statusLine":{"command":"node /etc/jailoc-tui-plugin/statusline.mjs claude","type":"command"}}`
	const plain = `{"statusLine":{"command":"node /etc/jailoc-tui-plugin/statusline.mjs claude","type":"command"}}`
	tests := []struct {
		name     string
		env      []string
		args     []string
		settings string
	}{
		{"opt-in with bypass", []string{approveJobReadsEnv + "=1"}, []string{"--dangerously-skip-permissions"}, hooks},
		{"opt-in with permission mode", []string{approveJobReadsEnv + "=1"}, []string{"--permission-mode", "bypassPermissions"}, hooks},
		{"opt-in with permission mode equals", []string{approveJobReadsEnv + "=1"}, []string{"--permission-mode=bypassPermissions"}, hooks},
		{"no opt-in", nil, []string{"--dangerously-skip-permissions"}, plain},
		{"opt-in other value", []string{approveJobReadsEnv + "=0"}, []string{"--dangerously-skip-permissions"}, plain},
		{"opt-in without bypass", []string{approveJobReadsEnv + "=1"}, []string{}, plain},
		{"opt-in with plan mode", []string{approveJobReadsEnv + "=1"}, []string{"--permission-mode", "plan"}, plain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, _ := agent.Lookup("claude")
			h.DefaultArgs = tt.args
			files, err := claudeFiles(&workspace.Resolved{Agent: h, Env: tt.env})
			if err != nil {
				t.Fatalf("claudeFiles() error = %v", err)
			}
			if got := string(files["claude-settings.json"]); got != tt.settings {
				t.Fatalf("claude-settings.json = %s; want %s", got, tt.settings)
			}
			_, hasHook := files["job-approval.mjs"]
			if want := tt.settings == hooks; hasHook != want {
				t.Fatalf("job-approval.mjs written = %v; want %v", hasHook, want)
			}
		})
	}
}

func TestJobApprovalHook(t *testing.T) {
	t.Parallel()

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := filepath.Join(t.TempDir(), "job-approval.mjs")
	if err := os.WriteFile(script, embed.JobApprovalJS(), 0o600); err != nil {
		t.Fatal(err)
	}
	job := t.TempDir()
	if real, err := filepath.EvalSymlinks(job); err == nil {
		job = real
	}
	outside := t.TempDir()
	for dir, file := range map[string]string{
		filepath.Join(job, "tmp", "bol", "ansible"): "README.md",
		outside: "secret.txt",
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // test dir
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		filepath.Join(job, "tmp", "bol", "escape.txt"): filepath.Join(outside, "secret.txt"),
		filepath.Join(job, "tmp", "out"):               outside,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	const prefix = "cd $CLAUDE_JOB_DIR/tmp/bol && "
	allowed := []string{
		"cd $CLAUDE_JOB_DIR/tmp/bol && pwd",
		prefix + "sed -n 11p ansible/README.md | cut -c1-400",
		prefix + "sed -n 11p ansible/README.md",
		prefix + "sed -n 1,20p ansible/README.md | cut -c1-80",
		"cd $CLAUDE_JOB_DIR/tmp/bol/ansible && sed -n 1p README.md",
	}
	denied := []string{
		"",
		"pwd",
		"cd $CLAUDE_JOB_DIR/tmp/bol",
		prefix + "pwd; id",
		prefix + "pwd && id",
		prefix + "pwd\nid",
		prefix + "pwd ",
		prefix + "pwd | cat",
		prefix + "pwd > x",
		prefix + "sed -n 11p ansible/README.md | cut -c1-400 | sh",
		prefix + "sed -n 11p ansible/README.md; id",
		prefix + "sed -n 11p ansible/README.md ansible/README.md",
		prefix + "sed -n 11p -i ansible/README.md",
		prefix + "sed -n w/x p ansible/README.md",
		prefix + "sed -n 11p ../bol/ansible/README.md",
		prefix + "sed -n 11p /etc/passwd",
		prefix + "sed -n 11p ~/x",
		prefix + "sed -n 11p $HOME/x",
		prefix + "sed -n 11p `id`",
		prefix + "sed -n 11p $(id)",
		prefix + "sed -n 11p ansible/missing.md",
		prefix + "sed -n 11p ansible",
		prefix + "sed -n 11p escape.txt",
		prefix + "sed -n 11p ansible/README.md | cut -f1",
		prefix + "sed -n 11p ansible/README.md | cut -c1-400 -d x",
		prefix + "cat ansible/README.md",
		prefix + "git status",
		prefix + "ssh host pwd",
		"cd $CLAUDE_JOB_DIR/tmp/../tmp/bol && pwd",
		"cd $CLAUDE_JOB_DIR/tmp/bol/.. && pwd",
		"cd $CLAUDE_JOB_DIR/tmp/out && pwd",
		"cd $CLAUDE_JOB_DIR/tmp/missing && pwd",
		"cd $CLAUDE_JOB_DIR/tmp/-x && pwd",
		"cd $CLAUDE_JOB_DIR/other && pwd",
		"cd ${CLAUDE_JOB_DIR}/tmp/bol && pwd",
		"cd \"$CLAUDE_JOB_DIR/tmp/bol\" && pwd",
		"cd $CLAUDE_JOB_DIR/tmp/bol && pwd # x",
		"cd " + job + "/tmp/bol && pwd",
		"cd $CLAUDE_JOB_DIR/tmp/$(id) && pwd",
		"cd $CLAUDE_JOB_DIR/tmp/bol&&pwd",
	}

	run := func(t *testing.T, env []string, session map[string]any) string {
		t.Helper()
		in, err := json.Marshal(session)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(node, script)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		cmd.Stdin = bytes.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("hook failed: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	session := func(command string) map[string]any {
		return map[string]any{
			"hook_event_name": "PermissionRequest",
			"permission_mode": "bypassPermissions",
			"tool_name":       "Bash",
			"tool_input":      map[string]any{"command": command},
		}
	}
	env := []string{"CLAUDE_JOB_DIR=" + job, approveJobReadsEnv + "=1"}
	const allow = `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}`

	for _, command := range allowed {
		t.Run("allow "+command, func(t *testing.T) {
			t.Parallel()
			if got := run(t, env, session(command)); got != allow {
				t.Fatalf("output = %q; want allow", got)
			}
		})
	}
	for _, command := range denied {
		t.Run("deny "+command, func(t *testing.T) {
			t.Parallel()
			if got := run(t, env, session(command)); got != "" {
				t.Fatalf("output = %q; want none", got)
			}
		})
	}

	valid := prefix + "pwd"
	with := func(key string, value any) map[string]any {
		s := session(valid)
		s[key] = value
		return s
	}
	tests := []struct {
		name    string
		env     []string
		session map[string]any
	}{
		{"opt-in unset", []string{"CLAUDE_JOB_DIR=" + job}, session(valid)},
		{"opt-in other value", []string{"CLAUDE_JOB_DIR=" + job, approveJobReadsEnv + "=true"}, session(valid)},
		{"job dir unset", []string{approveJobReadsEnv + "=1"}, session(valid)},
		{"job dir relative", []string{"CLAUDE_JOB_DIR=job", approveJobReadsEnv + "=1"}, session(valid)},
		{"job dir with traversal", []string{"CLAUDE_JOB_DIR=" + job + "/tmp/../tmp", approveJobReadsEnv + "=1"}, session(valid)},
		{"job dir with space", []string{"CLAUDE_JOB_DIR=" + job + " x", approveJobReadsEnv + "=1"}, session(valid)},
		{"job dir missing", []string{"CLAUDE_JOB_DIR=" + job + "/missing", approveJobReadsEnv + "=1"}, session(valid)},
		{"default mode", env, with("permission_mode", "default")},
		{"no mode", env, with("permission_mode", nil)},
		{"other tool", env, with("tool_name", "Read")},
		{"other event", env, with("hook_event_name", "PreToolUse")},
		{"command not a string", env, with("tool_input", map[string]any{"command": []string{valid}})},
		{"no tool input", env, with("tool_input", nil)},
	}
	for _, tt := range tests {
		t.Run("deny "+tt.name, func(t *testing.T) {
			t.Parallel()
			if got := run(t, tt.env, tt.session); got != "" {
				t.Fatalf("output = %q; want none", got)
			}
		})
	}
	t.Run("deny invalid input", func(t *testing.T) {
		t.Parallel()
		cmd := exec.Command(node, script)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		cmd.Stdin = strings.NewReader("not json")
		out, err := cmd.Output()
		if err != nil || len(out) != 0 {
			t.Fatalf("output = %q, %v; want none", out, err)
		}
	})
}
