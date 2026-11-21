package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestDesktopTOML(t *testing.T) {
	t.Parallel()
	var cfg Config
	in := "[defaults]\nenable_desktop = true\n[workspaces.w]\nenable_desktop = false\n"
	if _, err := toml.Decode(in, &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cfg.Defaults.EnableDesktop == nil || !*cfg.Defaults.EnableDesktop {
		t.Fatalf("Defaults.EnableDesktop = %v, want true", cfg.Defaults.EnableDesktop)
	}
	ws := cfg.Workspaces["w"]
	if ws.EnableDesktop == nil || *ws.EnableDesktop {
		t.Fatalf("Workspace.EnableDesktop = %v, want false", ws.EnableDesktop)
	}
	encoded, err := Encode(&cfg)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var roundTrip Config
	if _, err := toml.Decode(string(encoded), &roundTrip); err != nil {
		t.Fatalf("round-trip decode: %v\n%s", err, encoded)
	}
	if got := roundTrip.Defaults.EnableDesktop; got == nil || !*got {
		t.Fatalf("round-trip Defaults.EnableDesktop = %v\n%s", got, encoded)
	}
	if got := roundTrip.Workspaces["w"].EnableDesktop; got == nil || *got {
		t.Fatalf("round-trip Workspace.EnableDesktop = %v\n%s", got, encoded)
	}
}

func TestDesktopValidation(t *testing.T) {
	ws := "[workspaces.w]\npaths = [\"/home/u/p\"]\n"
	tests := []struct {
		name    string
		in      string
		wantErr string
	}{
		{name: "desktop on", in: ws + "enable_desktop = true\n"},
		{name: "desktop on with proxy routes", in: ws + "enable_desktop = true\n[workspaces.w.proxy]\napp = 3000\n"},
		{name: "defaults desktop on, workspace off, host_ports 6080", in: "[defaults]\nenable_desktop = true\nhost_ports = [6080, 5901]\n" + ws + "enable_desktop = false\n"},
		{name: "proxy desktop reserved", in: ws + "[workspaces.w.proxy]\ndesktop = 3000\n", wantErr: "reserved for enable_desktop"},
		{name: "proxy desktop reserved when off", in: ws + "enable_desktop = false\n[workspaces.w.proxy]\ndesktop = 3000\n", wantErr: "reserved for enable_desktop"},
		{name: "ports publish relay with desktop", in: ws + "enable_desktop = true\nports = [\"8000:6081\"]\n", wantErr: "6081"},
		{name: "ports publish desktop 6080", in: ws + "enable_desktop = true\nports = [6080]\n", wantErr: "6080"},
		{name: "ports publish 5901 with desktop", in: ws + "enable_desktop = true\nports = [\"8000:5901\"]\n"},
		{name: "ports host 6080 is fine", in: ws + "enable_desktop = true\nports = [\"6080:7000\"]\n"},
		{name: "ports 6080 without desktop", in: ws + "ports = [6080, 5901]\n"},
		{name: "defaults ports 5901 with desktop", in: "[defaults]\nenable_desktop = true\nports = [5901]\n" + ws},
		{name: "host_ports 6081 with desktop", in: ws + "enable_desktop = true\nhost_ports = [\"6081:7000\"]\n", wantErr: "6081"},
		{name: "host_ports 6080 with desktop", in: ws + "enable_desktop = true\nhost_ports = [6080]\n", wantErr: "6080"},
		{name: "host_ports 5901 with desktop", in: ws + "enable_desktop = true\nhost_ports = [\"5901:/tmp/a.sock\"]\n"},
		{name: "host_ports 6080 without desktop", in: ws + "host_ports = [6080, 5901]\n"},
		{name: "proxy route 6080 with desktop", in: ws + "enable_desktop = true\n[workspaces.w.proxy]\napp = 6080\n", wantErr: "6080"},
		{name: "proxy route 5901 with desktop", in: ws + "enable_desktop = true\n[workspaces.w.proxy]\napp = 5901\n"},
		{name: "proxy route 6080 with defaults desktop", in: "[defaults]\nenable_desktop = true\n" + ws + "[workspaces.w.proxy]\napp = 6080\n", wantErr: "6080"},
		{name: "proxy route 6080 without desktop", in: ws + "[workspaces.w.proxy]\napp = 6080\n"},
		{name: "proxy route 5901 with desktop disabled", in: "[defaults]\nenable_desktop = true\n" + ws + "enable_desktop = false\n[workspaces.w.proxy]\napp = 5901\n"},
		{name: "defaults host_ports 6080 with desktop override", in: "[defaults]\nhost_ports = [6080]\n" + ws + "enable_desktop = true\n", wantErr: "6080"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if err := os.MkdirAll(filepath.Join(home, "p"), 0o750); err != nil {
				t.Fatal(err)
			}
			var cfg Config
			if _, err := toml.Decode(tt.in, &cfg); err != nil {
				t.Fatalf("decode: %v", err)
			}
			err := Validate(&cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestDesktopWorkspaceNameIsDNSLabel(t *testing.T) {
	tests := []struct {
		name    string
		ws      string
		extra   string
		wantErr bool
	}{
		{name: "edge hyphen without desktop or proxy", ws: "-a", extra: ""},
		{name: "edge hyphen with desktop", ws: "-a", extra: "enable_desktop = true\n", wantErr: true},
		{name: "long name with desktop", ws: strings.Repeat("a", 64), extra: "enable_desktop = true\n", wantErr: true},
		{name: "63 name with desktop", ws: strings.Repeat("a", 63), extra: "enable_desktop = true\n"},
		{name: "valid with desktop", ws: "my-ws", extra: "enable_desktop = true\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			in := "[workspaces." + tt.ws + "]\npaths = [\"/home/u/p\"]\n" + tt.extra
			var cfg Config
			if _, err := toml.Decode(in, &cfg); err != nil {
				t.Fatalf("decode: %v", err)
			}
			err := Validate(&cfg)
			if tt.wantErr != (err != nil) {
				t.Fatalf("Validate error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "DNS label") {
				t.Fatalf("Validate error = %v, want DNS label", err)
			}
		})
	}
}

func TestDefaultConfigDocumentsDesktop(t *testing.T) {
	t.Parallel()
	if n := strings.Count(defaultConfigContent, "# enable_desktop = false"); n != 2 {
		t.Errorf("enable_desktop template lines = %d, want 2 (defaults and workspace)", n)
	}
}
