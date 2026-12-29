//go:build darwin || linux

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/agentstate"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestWithClaudeBypass(t *testing.T) {
	bypass := []string{"--dangerously-skip-permissions"}
	const hostSettings = `{"model":"opus"}`
	merged := `{"model":"opus","permissions":{"defaultMode":"bypassPermissions"},"skipDangerousModePermissionPrompt":true}`
	tests := []struct {
		name      string
		args      []string
		host      string // host ~/.claude/settings.json, "" for none
		snapshots []string
		want      string // staged settings; "" when no snapshot binds the file
	}{
		{name: "host file merged", args: bypass, host: hostSettings, want: merged},
		{name: "explicit values kept", args: bypass, host: `{"skipDangerousModePermissionPrompt":false,"permissions":{"defaultMode":"plan"}}`, want: `{"skipDangerousModePermissionPrompt":false,"permissions":{"defaultMode":"plan"}}`},
		{name: "no host file adds no snapshot", args: bypass},
		{name: "opt-out copies the host file", args: nil, host: hostSettings, want: hostSettings},
		{name: "invalid host file staged as is", args: bypass, host: `{"model":`, want: `{"model":`},
		{name: "removed snapshot stays removed", args: bypass, host: hostSettings, snapshots: []string{":" + agentstate.ClaudeUserSettings}},
		{name: "configured snapshot kept", args: bypass, host: hostSettings, snapshots: []string{"{HOME}/other.json:" + agentstate.ClaudeUserSettings + ":ro"}, want: `{"configured":true}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			if tt.host != "" {
				if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(tt.host), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h, _ := agent.Lookup("claude")
			h.DefaultArgs = tt.args
			ws := &workspace.Resolved{Name: "w", Agent: h, ImportAgentConfig: true}
			for _, spec := range tt.snapshots {
				spec = strings.ReplaceAll(spec, "{HOME}", home)
				if host, _, ok := strings.Cut(spec, ":"); ok && host != "" {
					if err := os.WriteFile(host, []byte(`{"configured":true}`), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				ws.Snapshots = append(ws.Snapshots, spec)
			}
			snapshots, err := vmSnapshots(ws, nil)
			if err != nil {
				t.Fatalf("vmSnapshots: %v", err)
			}
			state := t.TempDir()
			binds, err := stageSnapshots(t.Context(), ws, state, snapshots, "")
			if err != nil {
				t.Fatalf("stageSnapshots: %v", err)
			}
			got, bound := "", false
			for _, b := range binds {
				if b.Target == agentstate.ClaudeUserSettings {
					staged := filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, strings.TrimPrefix(b.Source, guest.SnapshotsDir+"/"))
					data, err := os.ReadFile(staged) //nolint:gosec // G304: test file
					if err != nil {
						t.Fatal(err)
					}
					got, bound = string(data), true
				}
			}
			// Merged settings are re-indented JSON.
			if bound != (tt.want != "") || strings.Join(strings.Fields(got), "") != tt.want {
				t.Fatalf("settings = %q (bound %v), want %q", got, bound, tt.want)
			}
			if tt.host != "" {
				if onHost, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); string(onHost) != tt.host { //nolint:gosec // G304: test file
					t.Fatalf("host settings changed to %q", onHost)
				}
			}
		})
	}
}
