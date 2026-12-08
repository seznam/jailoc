package guest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLookCommand(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tool"), []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: executable test program
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "elsewhere"), []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: executable test program
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "sub"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		command string
		wantErr bool
	}{
		{name: "absolute", command: "/bin/sh"},
		{name: "in PATH", command: "sh"},
		{name: "relative to dir", command: "./tool"},
		{name: "dotdot after symlink", command: "./link/../elsewhere"},
		{name: "missing absolute", command: "/nonexistent/cmd", wantErr: true},
		{name: "missing relative", command: "./missing", wantErr: true},
		{name: "dotdot after missing dir", command: "./missing/../tool", wantErr: true},
		{name: "missing in PATH", command: "jailoc-no-such-command", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := lookCommand(dir, tt.command)
			if (err != nil) != tt.wantErr {
				t.Fatalf("lookCommand(%q) = %v, want error %v", tt.command, err, tt.wantErr)
			}
		})
	}
}

// A relative PATH entry resolves from the working directory, which Exec
// changes to dir only after lookCommand ran: a match there must not reject
// a command Exec finds elsewhere. Not parallel: it changes the working
// directory and PATH.
func TestLookCommandRelativePATH(t *testing.T) {
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, "bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	abs := t.TempDir()
	for _, p := range []string{filepath.Join(cwd, "bin", "tool"), filepath.Join(abs, "tool")} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: executable test program
			t.Fatal(err)
		}
	}
	t.Chdir(cwd)
	t.Setenv("PATH", "bin:"+abs)
	if err := lookCommand(t.TempDir(), "tool"); err != nil {
		t.Fatalf("lookCommand(tool) = %v, want nil", err)
	}
}
