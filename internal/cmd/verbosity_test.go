package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runCLI runs the real CLI in a subprocess with an isolated HOME and a
// one-workspace configuration, and returns its stdout and stderr.
func runCLI(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()

	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[workspaces.zz-verbosity]\npaths = []\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	var out, errOut bytes.Buffer
	cmd := exec.Command(exe, append(args, "--config", cfgPath)...) //nolint:gosec // G204: re-executes the test binary
	cmd.Env = append(os.Environ(), "HOME="+home, runCLIEnv+"=1")
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

func TestVerbosityFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		args      []string
		wantInfo  bool
		wantDebug bool
	}{
		{"default is silent", []string{"list"}, false, false},
		{"-v after subcommand", []string{"list", "-v"}, true, false},
		{"-v before subcommand", []string{"-v", "list"}, true, false},
		{"--verbose", []string{"list", "--verbose"}, true, false},
		{"-vv after subcommand", []string{"list", "-vv"}, true, true},
		{"-vv before subcommand", []string{"-vv", "list"}, true, true},
		{"-v repeated across positions", []string{"-v", "list", "-v"}, true, true},
		{"-vvv", []string{"list", "-vvv"}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stdout, stderr, err := runCLI(t, tt.args...)
			if err != nil {
				t.Fatalf("jailoc %s: %v\nstderr:\n%s", strings.Join(tt.args, " "), err, stderr)
			}
			if !strings.Contains(stdout, "zz-verbosity") {
				t.Errorf("stdout lacks the workspace list:\n%s", stdout)
			}
			if strings.Contains(stdout, "level=") {
				t.Errorf("log records on stdout:\n%s", stdout)
			}
			if got := strings.Contains(stderr, "level=INFO"); got != tt.wantInfo {
				t.Errorf("INFO on stderr = %v, want %v\nstderr:\n%s", got, tt.wantInfo, stderr)
			}
			if got := strings.Contains(stderr, "level=DEBUG"); got != tt.wantDebug {
				t.Errorf("DEBUG on stderr = %v, want %v\nstderr:\n%s", got, tt.wantDebug, stderr)
			}
			if tt.wantDebug && !strings.Contains(stderr, `msg="loading config"`) {
				t.Errorf("stderr lacks the config loading record:\n%s", stderr)
			}
		})
	}
}

func TestVersionFlags(t *testing.T) {
	t.Parallel()

	long, _, err := runCLI(t, "--version")
	if err != nil {
		t.Fatalf("--version: %v", err)
	}
	short, _, err := runCLI(t, "-V")
	if err != nil {
		t.Fatalf("-V: %v", err)
	}
	if !strings.Contains(long, "v9.9.9-test (commit: abc, built: now)") {
		t.Errorf("--version stdout = %q, want the version", long)
	}
	if short != long {
		t.Errorf("-V stdout = %q, --version stdout = %q; want the same", short, long)
	}
}
