package embed_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	jailocembed "github.com/seznam/jailoc/internal/embed"
)

// runJobDirHook runs the embedded hook under node with stdin and the given
// CLAUDE_JOB_DIR (unset when jobDir is nil) and returns its stdout.
func runJobDirHook(t *testing.T, script, stdin string, jobDir *string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	cmd := exec.Command(node, script) //nolint:gosec // script is written by the test, node is looked up on PATH
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = []string{}
	if jobDir != nil {
		cmd.Env = append(cmd.Env, "CLAUDE_JOB_DIR="+*jobDir)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("hook failed: %v, stderr %q", err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("hook stderr = %q", stderr.String())
	}
	return stdout.String()
}

func hookInput(t *testing.T, mode, tool string, toolInput map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse",
		"permission_mode": mode,
		"tool_name":       tool,
		"tool_input":      toolInput,
	})
	if err != nil {
		t.Fatalf("encode hook input: %v", err)
	}
	return string(data)
}

func TestClaudeJobDirHook(t *testing.T) {
	t.Parallel()

	script := filepath.Join(t.TempDir(), "hook.mjs")
	if err := os.WriteFile(script, jailocembed.ClaudeJobDirHookJS(), 0o600); err != nil {
		t.Fatalf("write hook: %v", err)
	}
	const jobDir = "/home/agent/.claude/jobs/job-1"

	rewrites := []struct{ name, command, want string }{
		{"unquoted", "cd $CLAUDE_JOB_DIR/tmp/bol && ls -la", "cd " + jobDir + "/tmp/bol && ls -la"},
		{"braces", "cd ${CLAUDE_JOB_DIR}/tmp/bol && ls", "cd " + jobDir + "/tmp/bol && ls"},
		{"double quoted", `cd "$CLAUDE_JOB_DIR/tmp/bol" && make test`, `cd "` + jobDir + `/tmp/bol" && make test`},
		{"double quoted braces", `cd "${CLAUDE_JOB_DIR}/tmp/bol"&&make`, `cd "` + jobDir + `/tmp/bol"&&make`},
		{"job dir itself", "cd $CLAUDE_JOB_DIR && pwd", "cd " + jobDir + " && pwd"},
		{"leading whitespace", "  cd  $CLAUDE_JOB_DIR/tmp/bol  && ls", "  cd  " + jobDir + "/tmp/bol  && ls"},
		{
			"rest is kept verbatim",
			"cd $CLAUDE_JOB_DIR/tmp/bol && echo $CLAUDE_JOB_DIR \"$(id)\"; ls | wc -l\nrm -r x\n",
			"cd " + jobDir + "/tmp/bol && echo $CLAUDE_JOB_DIR \"$(id)\"; ls | wc -l\nrm -r x\n",
		},
	}
	for _, tt := range rewrites {
		t.Run("rewrites "+tt.name, func(t *testing.T) {
			t.Parallel()
			toolInput := map[string]any{"command": tt.command, "description": "d", "timeout": 5000}
			out := runJobDirHook(t, script, hookInput(t, "bypassPermissions", "Bash", toolInput), new(jobDir))
			want := map[string]any{"hookSpecificOutput": map[string]any{
				"hookEventName": "PreToolUse",
				"updatedInput":  map[string]any{"command": tt.want, "description": "d", "timeout": float64(5000)},
			}}
			var got map[string]any
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("stdout = %q: %v", out, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("output = %v, want %v", got, want)
			}
		})
	}

	passes := []struct {
		name, mode, tool, command string
		jobDir                    *string
	}{
		{"default mode", "default", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new(jobDir)},
		{"other tool", "bypassPermissions", "Write", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new(jobDir)},
		{"single quoted", "bypassPermissions", "Bash", "cd '$CLAUDE_JOB_DIR/tmp/bol' && ls", new(jobDir)},
		{"not leading", "bypassPermissions", "Bash", "echo hi; cd $CLAUDE_JOB_DIR/tmp/bol && ls", new(jobDir)},
		{"no and", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol; ls", new(jobDir)},
		{"other variable", "bypassPermissions", "Bash", "cd $HOME/tmp/bol && ls", new(jobDir)},
		{"longer variable", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIRX/tmp/bol && ls", new(jobDir)},
		{"parent segment", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/../bol && ls", new(jobDir)},
		{"current segment", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/./bol && ls", new(jobDir)},
		{"command substitution", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/$(id) && ls", new(jobDir)},
		{"glob", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/* && ls", new(jobDir)},
		{"tilde", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/~root && ls", new(jobDir)},
		{"unset job dir", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", nil},
		{"empty job dir", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("")},
		{"relative job dir", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("jobs/1")},
		{"job dir with space", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("/jobs/a b")},
		{"job dir with substitution", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("/jobs/$(id)")},
		{"job dir with parent", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("/jobs/../x")},
		{"job dir with empty segment", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("/jobs//x")},
		{"job dir with trailing slash", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("/jobs/x/")},
		{"job dir with newline", "bypassPermissions", "Bash", "cd $CLAUDE_JOB_DIR/tmp/bol && ls", new("/jobs/x\ny")},
	}
	for _, tt := range passes {
		t.Run("passes "+tt.name, func(t *testing.T) {
			t.Parallel()
			in := hookInput(t, tt.mode, tt.tool, map[string]any{"command": tt.command})
			if out := runJobDirHook(t, script, in, tt.jobDir); out != "" {
				t.Fatalf("stdout = %q, want none", out)
			}
		})
	}

	for name, in := range map[string]string{
		"invalid json": "{",
		"wrong event":  `{"hook_event_name":"PermissionRequest","permission_mode":"bypassPermissions","tool_name":"Bash","tool_input":{"command":"cd $CLAUDE_JOB_DIR && pwd"}}`,
		"empty stdin":  "",
		"no command":   hookInput(t, "bypassPermissions", "Bash", map[string]any{"file": "x"}),
		"null input":   `{"permission_mode":"bypassPermissions","tool_name":"Bash","tool_input":null}`,
	} {
		t.Run("passes "+name, func(t *testing.T) {
			t.Parallel()
			if out := runJobDirHook(t, script, in, new(jobDir)); out != "" {
				t.Fatalf("stdout = %q, want none", out)
			}
		})
	}
}
