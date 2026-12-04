//go:build darwin || linux

package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestOOMKills(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	line := func(at time.Time, rest string) string {
		return "time=" + at.Format(time.RFC3339Nano) + ` level=WARN msg="out of memory: kernel killed a process" ` + rest
	}
	tests := []struct {
		name    string
		before  []string
		console []string
		want    []string
	}{
		{
			name: "kills since the session start",
			before: []string{
				line(start.Add(-2*time.Hour), "pid=10 process=old anon_rss_mib=100 oom_score_adj=0"),
			},
			console: []string{
				`time=2026-11-24T12:00:01Z level=INFO msg="ssh connection" user=agent`,
				line(start.Add(time.Minute), "pid=271 process=gopls anon_rss_mib=1536 oom_score_adj=0"),
				line(start.Add(2*time.Minute), `pid=300 process="node (v8)" anon_rss_mib=3072 oom_score_adj=-500`),
			},
			want: []string{"gopls (pid 271, 1536 MiB)", "node (v8) (pid 300, 3072 MiB)"},
		},
		{
			name: "guest clock behind the host",
			console: []string{
				line(start.Add(-10*time.Minute).In(time.FixedZone("CET", 3600)), "pid=271 process=gopls anon_rss_mib=1536 oom_score_adj=0"),
			},
			want: []string{"gopls (pid 271, 1536 MiB)"},
		},
		{
			name: "latest kills only",
			console: []string{
				line(start.Add(1*time.Minute), "pid=1 process=a anon_rss_mib=1 oom_score_adj=0"),
				line(start.Add(2*time.Minute), "pid=2 process=b anon_rss_mib=2 oom_score_adj=0"),
				line(start.Add(3*time.Minute), "pid=3 process=c anon_rss_mib=3 oom_score_adj=0"),
				line(start.Add(4*time.Minute), "pid=4 process=d anon_rss_mib=4 oom_score_adj=0"),
			},
			want: []string{"b (pid 2, 2 MiB)", "c (pid 3, 3 MiB)", "d (pid 4, 4 MiB)"},
		},
		{
			name: "control characters escaped",
			console: []string{
				line(start.Add(time.Minute), `pid=5 process="evil\x1b[2J" anon_rss_mib=5 oom_score_adj=0`),
			},
			want: []string{`evil\x1b[2J (pid 5, 5 MiB)`},
		},
		{
			name:    "no kills",
			console: []string{`time=2026-11-24T12:00:01Z level=INFO msg="ssh connection" user=agent`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			path := vm.ConsoleLogPath(stateDir)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.Join(tt.before, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot := consoleSnapshot(stateDir)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: test temp path
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(strings.Join(tt.console, "\n") + "\n"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if got := oomKills(stateDir, snapshot); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("oomKills() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOOMKillsWithoutConsoleLog(t *testing.T) {
	t.Parallel()
	if got := oomKills(t.TempDir(), nil); got != nil {
		t.Fatalf("oomKills() = %q, want none", got)
	}
}

func TestOOMKillsAcrossRotation(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	path := vm.ConsoleLogPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	old := `time=2026-11-24T12:00:00Z level=WARN msg="out of memory: kernel killed a process" pid=1 process=old anon_rss_mib=1` + "\n"
	fresh := `time=2026-11-24T11:00:00Z level=WARN msg="out of memory: kernel killed a process" pid=2 process=new anon_rss_mib=2` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := consoleSnapshot(stateDir)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: test temp path
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(fresh); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".1", path+".2"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fresh), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"new (pid 2, 2 MiB)", "new (pid 2, 2 MiB)"}
	if got := oomKills(stateDir, snapshot); !reflect.DeepEqual(got, want) {
		t.Fatalf("oomKills() = %q, want %q", got, want)
	}
}

func TestOOMKillsTailLimit(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	path := vm.ConsoleLogPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	line := `time=2026-11-24T12:00:00Z level=WARN msg="out of memory: kernel killed a process" pid=1 process=old anon_rss_mib=1` + "\n"
	last := `time=2026-11-24T12:00:00Z level=WARN msg="out of memory: kernel killed a process" pid=2 process=new anon_rss_mib=2` + "\n"
	if err := os.WriteFile(path, []byte(line+strings.Repeat("x", oomConsoleTail)+"\n"+last), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"new (pid 2, 2 MiB)"}
	if got := oomKills(stateDir, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("oomKills() = %q, want %q", got, want)
	}
}

func TestAgentExitErrorWaitsForLateOOMReport(t *testing.T) {
	t.Parallel()
	opencode1, _ := agent.Lookup("opencode1")
	ws := &workspace.Resolved{Name: "szn", Agent: opencode1}
	earlier := `time=2026-11-24T12:00:00Z level=WARN msg="out of memory: kernel killed a process" pid=1 process=gopls anon_rss_mib=1` + "\n"
	tests := []struct {
		name string
		code int
		late string
		want string
	}{
		{
			name: "agent killed",
			code: -1,
			late: `time=2026-11-24T12:00:01Z level=WARN msg="out of memory: kernel killed a process" pid=2 process=opencode anon_rss_mib=2` + "\n",
			want: "opencode was killed by a signal; the VM ran out of memory and the kernel killed gopls (pid 1, 1 MiB), opencode (pid 2, 2 MiB);",
		},
		{
			name: "child killed, agent failed",
			code: 1,
			late: `time=2026-11-24T12:00:01Z level=WARN msg="out of memory: kernel killed a process" pid=3 process=node anon_rss_mib=3` + "\n",
			want: "opencode exited with status 1; the VM ran out of memory and the kernel killed gopls (pid 1, 1 MiB), node (pid 3, 3 MiB);",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			path := vm.ConsoleLogPath(stateDir)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			snapshot := consoleSnapshot(stateDir)
			if err := os.WriteFile(path, []byte(earlier), 0o600); err != nil {
				t.Fatal(err)
			}
			settle := make(chan time.Time)
			result := make(chan error, 1)
			go func() { result <- agentExitError(ws, tt.code, true, stateDir, snapshot, settle) }()
			// The report reaches the console log after the exit status.
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: test temp path
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(tt.late); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			settle <- time.Time{}
			select {
			case err := <-result:
				assertContains(t, err.Error(), tt.want)
			case <-time.After(10 * time.Second):
				t.Fatal("agentExitError did not return after settle")
			}
		})
	}
}

func TestFormatAgentExitErrorOOM(t *testing.T) {
	t.Parallel()
	opencode1, _ := agent.Lookup("opencode1")
	ws := &workspace.Resolved{Name: "szn", Agent: opencode1}
	tests := []struct {
		name     string
		code     int
		oom      []string
		want     string
		wantNone string
	}{
		{
			name: "agent killed",
			code: -1,
			oom:  []string{"opencode (pid 271, 3072 MiB)"},
			want: `opencode was killed by a signal; the VM ran out of memory and the kernel killed opencode (pid 271, 3072 MiB); raise memory of workspace "szn" or run fewer memory-hungry jobs at once`,
		},
		{
			name:     "child killed, agent failed",
			code:     1,
			oom:      []string{"gopls (pid 300, 1536 MiB)"},
			want:     "opencode exited with status 1; the VM ran out of memory and the kernel killed gopls (pid 300, 1536 MiB)",
			wantNone: "exec --",
		},
		{
			name: "killed without OOM",
			code: -1,
			want: "opencode was killed by a signal; run `jailoc -w szn exec -- opencode --print-logs` for details",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := formatAgentExitError(ws, tt.code, true, tt.oom)
			assertContains(t, err.Error(), tt.want)
			if tt.wantNone != "" && strings.Contains(err.Error(), tt.wantNone) {
				t.Fatalf("formatAgentExitError() = %v, want no %q", err, tt.wantNone)
			}
		})
	}
}
