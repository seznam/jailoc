package guest

import (
	"errors"
	"os"
	"os/exec"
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

// Exec searches PATH after changing to dir, so a relative entry resolves
// from dir, not from the working directory of lookCommand, and a match in it
// fails with exec.ErrDot. Not parallel: it changes the working directory and
// PATH.
func TestLookCommandRelativePATH(t *testing.T) {
	cwd, dir, abs := t.TempDir(), t.TempDir(), t.TempDir()
	for _, p := range []string{
		filepath.Join(cwd, "bin", "caller-only"),
		filepath.Join(cwd, "bin", "caller-and-abs"), filepath.Join(abs, "caller-and-abs"),
		filepath.Join(dir, "bin", "dir-only"),
		filepath.Join(dir, "bin", "dir-and-abs"), filepath.Join(abs, "dir-and-abs"),
		filepath.Join(abs, "abs-only"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // G306: executable test program
			t.Fatal(err)
		}
	}
	t.Chdir(cwd)
	t.Setenv("PATH", "bin:"+abs)
	tests := []struct {
		command string
		want    error
	}{
		{command: "abs-only"},
		{command: "caller-and-abs"},
		{command: "caller-only", want: exec.ErrNotFound},
		{command: "dir-only", want: exec.ErrDot},
		{command: "dir-and-abs", want: exec.ErrDot},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			err := lookCommand(dir, tt.command)
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("lookCommand(%q) = %v, want %v", tt.command, err, tt.want)
			}
		})
	}
}
