//go:build darwin || linux

package proxyhost

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeFiles(files map[string]string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		c, ok := files[path]
		if !ok {
			return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
		}
		return []byte(c), nil
	}
}

func TestDetectLinuxResolution(t *testing.T) {
	t.Parallel()

	stub := "# managed\nnameserver 127.0.0.53\noptions edns0 trust-ad\nsearch lan\n"
	tests := []struct {
		name       string
		files      map[string]string
		active     bool
		nilReader  bool
		want       bool
		wantReason string
	}{
		{
			name:   "stub resolv.conf and resolve",
			files:  map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files resolve [!UNAVAIL=return] dns\n"},
			active: true, want: true,
		},
		{
			name:   "stub resolv.conf without nsswitch hosts resolve",
			files:  map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "passwd: files\nhosts: files dns\n"},
			active: true, want: true,
		},
		{
			name:   "stub resolv.conf and unreadable nsswitch",
			files:  map[string]string{"/etc/resolv.conf": stub},
			active: true, want: true,
		},
		{
			name:   "nameserver stub after a comment",
			files:  map[string]string{"/etc/resolv.conf": "# nameserver 192.168.1.1\n;nameserver 10.0.0.1\nnameserver 127.0.0.53\n", "/etc/nsswitch.conf": "hosts: files dns\n"},
			active: true, want: true,
		},
		{
			name:   "repeated stub nameserver",
			files:  map[string]string{"/etc/resolv.conf": "nameserver 127.0.0.53\nnameserver 127.0.0.53\n", "/etc/nsswitch.conf": "hosts: files dns\n"},
			active: true, want: true,
		},
		{
			name:       "stub first then another nameserver",
			files:      map[string]string{"/etc/resolv.conf": "nameserver 127.0.0.53\nnameserver 192.168.1.1\n", "/etc/nsswitch.conf": "hosts: files resolve dns\n"},
			active:     true,
			wantReason: "does not name the systemd-resolved stub",
		},
		{
			name:       "another nameserver then stub",
			files:      map[string]string{"/etc/resolv.conf": "nameserver 192.168.1.1\nnameserver 127.0.0.53\n", "/etc/nsswitch.conf": "hosts: files resolve dns\n"},
			active:     true,
			wantReason: "does not name the systemd-resolved stub",
		},
		{
			name:       "stub between other nameservers",
			files:      map[string]string{"/etc/resolv.conf": "nameserver 192.168.1.1\nnameserver 127.0.0.53\nnameserver 10.0.0.1\n"},
			active:     true,
			wantReason: "does not name the systemd-resolved stub",
		},
		{
			name:       "resolv.conf without nameserver directives",
			files:      map[string]string{"/etc/resolv.conf": "search lan\noptions edns0\n# nameserver 127.0.0.53\n", "/etc/nsswitch.conf": "hosts: files dns\n"},
			active:     true,
			wantReason: "does not name the systemd-resolved stub",
		},
		{
			name:       "nsswitch hosts files only",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files\n"},
			active:     true,
			wantReason: "neither dns nor resolve",
		},
		{
			name:       "nsswitch hosts files and myhostname",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files myhostname\n"},
			active:     true,
			wantReason: "neither dns nor resolve",
		},
		{
			name:       "nsswitch hosts empty",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts:\n"},
			active:     true,
			wantReason: "neither dns nor resolve",
		},
		{
			name:       "nsswitch dns only in a comment",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files myhostname # dns resolve\n"},
			active:     true,
			wantReason: "neither dns nor resolve",
		},
		{
			name:       "nsswitch resolve with a direct resolv.conf",
			files:      map[string]string{"/etc/resolv.conf": "nameserver 192.168.1.1\n", "/etc/nsswitch.conf": "hosts: files resolve dns\n"},
			active:     true,
			wantReason: "does not name the systemd-resolved stub",
		},
		{
			name:   "mdns_minimal after dns is harmless",
			files:  map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files dns mdns4_minimal [NOTFOUND=return]\n"},
			active: true, want: true,
		},
		{
			name:   "mdns_minimal without return is harmless",
			files:  map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files mdns4_minimal dns\n"},
			active: true, want: true,
		},
		{
			name:   "commented mdns line is ignored",
			files:  map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files resolve dns # mdns4_minimal [NOTFOUND=return]\n"},
			active: true, want: true,
		},
		{
			name:       "resolved not active",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files resolve dns\n"},
			active:     false,
			wantReason: "not active",
		},
		{
			name:       "applications bypass resolved",
			files:      map[string]string{"/etc/resolv.conf": "nameserver 192.168.1.1\n", "/etc/nsswitch.conf": "hosts: files dns\n"},
			active:     true,
			wantReason: "does not name the systemd-resolved stub",
		},
		{
			name:       "no resolver files",
			files:      map[string]string{},
			active:     true,
			wantReason: "does not name the systemd-resolved stub",
		},
		{
			name:       "mdns4_minimal returns before resolve",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files mdns4_minimal [NOTFOUND=return] resolve [!UNAVAIL=return] dns\n"},
			active:     true,
			wantReason: "mdns_minimal",
		},
		{
			name:       "mdns_minimal returns before dns",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts:\tfiles mdns_minimal [NOTFOUND=return] dns\n"},
			active:     true,
			wantReason: "mdns_minimal",
		},
		{
			name:       "mdns with a multi-status action list",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files mdns4_minimal [NOTFOUND=return UNAVAIL=continue] dns\n"},
			active:     true,
			wantReason: "mdns_minimal",
		},
		{
			name:       "mdns with NOTFOUND=return after another status",
			files:      map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files mdns4_minimal [UNAVAIL=continue NOTFOUND=return] dns\n"},
			active:     true,
			wantReason: "mdns_minimal",
		},
		{
			name:   "mdns with a negated NOTFOUND action is harmless",
			files:  map[string]string{"/etc/resolv.conf": stub, "/etc/nsswitch.conf": "hosts: files mdns4_minimal [!NOTFOUND=return] dns\n"},
			active: true, want: true,
		},
		{
			name:       "no reader",
			nilReader:  true,
			active:     true,
			wantReason: "cannot inspect",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			read := fakeFiles(tt.files)
			if tt.nilReader {
				read = nil
			}
			got := DetectLinuxResolution(read, tt.active)
			if got.Resolved != tt.want {
				t.Fatalf("Resolved = %v (%s), want %v", got.Resolved, got.Reason, tt.want)
			}
			if got.Reason == "" {
				t.Error("Reason is empty")
			}
			if tt.wantReason != "" && !strings.Contains(got.Reason, tt.wantReason) {
				t.Errorf("Reason = %q, want it to contain %q", got.Reason, tt.wantReason)
			}
		})
	}
}

func TestFindTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil { //nolint:gosec // G306: test fixture needs the exec bit
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", name, err)
		}
		return p
	}
	exe := write("exe", 0o755)
	exe2 := write("exe2", 0o755)
	noexec := write("noexec", 0o644)
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o750); err != nil {
		t.Fatal(err)
	}
	adir := filepath.Join(dir, "adir")
	missing := filepath.Join(dir, "missing")

	tests := []struct {
		name       string
		candidates []string
		want       string
		wantErr    bool
	}{
		{"first match wins", []string{exe, exe2}, exe, false},
		{"skips missing", []string{missing, exe2}, exe2, false},
		{"skips non-executable", []string{noexec, exe}, exe, false},
		{"skips directories", []string{adir, exe}, exe, false},
		{"skips relative paths", []string{"exe", exe}, exe, false},
		{"none usable", []string{missing, noexec, adir, "exe"}, "", true},
		{"no candidates", nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := FindTool("tool", tt.candidates...)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("FindTool = %q, %v, want %q (err %v)", got, err, tt.want, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "tool") {
				t.Errorf("error %q does not name the tool", err)
			}
		})
	}
}
