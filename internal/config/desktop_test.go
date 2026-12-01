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
	in := "[defaults.desktop]\nenable = true\nchrome = true\nchrome_version = \"158.0.8127.107\"\n[workspaces.w.desktop]\nenable = false\n"
	if _, err := toml.Decode(in, &cfg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	dd := cfg.Defaults.Desktop.Get()
	if dd.Enable == nil || !*dd.Enable || dd.Chrome == nil || !*dd.Chrome || dd.ChromeVersion != "158.0.8127.107" {
		t.Fatalf("Defaults.Desktop = %+v, want enable, chrome and chrome_version set", dd)
	}
	wd := cfg.Workspaces["w"].Desktop.Get()
	if wd.Enable == nil || *wd.Enable || wd.Chrome != nil || wd.ChromeVersion != "" {
		t.Fatalf("Workspace.Desktop = %+v, want only enable = false", wd)
	}
	encoded, err := Encode(&cfg)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var roundTrip Config
	if _, err := toml.Decode(string(encoded), &roundTrip); err != nil {
		t.Fatalf("round-trip decode: %v\n%s", err, encoded)
	}
	rd := roundTrip.Defaults.Desktop.Get()
	if rd.Enable == nil || !*rd.Enable || rd.Chrome == nil || !*rd.Chrome || rd.ChromeVersion != "158.0.8127.107" {
		t.Fatalf("round-trip Defaults.Desktop = %+v\n%s", rd, encoded)
	}
	if got := roundTrip.Workspaces["w"].Desktop.Get().Enable; got == nil || *got {
		t.Fatalf("round-trip Workspace.Desktop.Enable = %v\n%s", got, encoded)
	}
}

func TestResolveDesktop(t *testing.T) {
	t.Parallel()
	yes, no := new(true), new(false)
	tests := []struct {
		name         string
		defaults, ws Desktop
		wantEnable   bool
		wantChrome   bool
	}{
		{name: "nothing set"},
		{name: "workspace enables", ws: Desktop{Enable: yes}, wantEnable: true},
		{name: "defaults enable", defaults: Desktop{Enable: yes}, wantEnable: true},
		{name: "workspace disables defaults", defaults: Desktop{Enable: yes, Chrome: yes}, ws: Desktop{Enable: no}},
		{name: "chrome needs the desktop", ws: Desktop{Chrome: yes}},
		{name: "workspace chrome", ws: Desktop{Enable: yes, Chrome: yes}, wantEnable: true, wantChrome: true},
		{name: "chrome inherited field by field", defaults: Desktop{Chrome: yes}, ws: Desktop{Enable: yes}, wantEnable: true, wantChrome: true},
		{name: "workspace turns chrome off", defaults: Desktop{Enable: yes, Chrome: yes}, ws: Desktop{Chrome: no}, wantEnable: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			enable, chrome := ResolveDesktop(tt.defaults, tt.ws)
			if enable != tt.wantEnable || chrome != tt.wantChrome {
				t.Errorf("ResolveDesktop = (%v, %v), want (%v, %v)", enable, chrome, tt.wantEnable, tt.wantChrome)
			}
		})
	}
}

func TestDesktopValidation(t *testing.T) {
	ws := "[workspaces.w]\npaths = [\"/home/u/p\"]\n"
	on := "[workspaces.w.desktop]\nenable = true\n"
	off := "[workspaces.w.desktop]\nenable = false\n"
	defOn := "[defaults.desktop]\nenable = true\n"
	tests := []struct {
		name    string
		in      string
		wantErr string
	}{
		{name: "desktop on", in: ws + on},
		{name: "desktop on with proxy routes", in: ws + "[workspaces.w.proxy]\napp = 3000\n" + on},
		{name: "defaults desktop on, workspace off, host_ports 6080", in: "[defaults]\nhost_ports = [6080, 5901]\n" + defOn + ws + off},
		{name: "proxy desktop reserved", in: ws + "[workspaces.w.proxy]\ndesktop = 3000\n", wantErr: "reserved for the desktop"},
		{name: "proxy desktop reserved when off", in: ws + "[workspaces.w.proxy]\ndesktop = 3000\n" + off, wantErr: "reserved for the desktop"},
		{name: "ports publish relay with desktop", in: ws + "ports = [\"8000:6081\"]\n" + on, wantErr: "6081"},
		{name: "ports publish desktop 6080", in: ws + "ports = [6080]\n" + on, wantErr: "6080"},
		{name: "ports publish 5901 with desktop", in: ws + "ports = [\"8000:5901\"]\n" + on},
		{name: "ports host 6080 is fine", in: ws + "ports = [\"6080:7000\"]\n" + on},
		{name: "ports 6080 without desktop", in: ws + "ports = [6080, 5901]\n"},
		{name: "defaults ports 5901 with desktop", in: "[defaults]\nports = [5901]\n" + defOn + ws},
		{name: "host_ports 6081 with desktop", in: ws + "host_ports = [\"6081:7000\"]\n" + on, wantErr: "6081"},
		{name: "host_ports 6080 with desktop", in: ws + "host_ports = [6080]\n" + on, wantErr: "6080"},
		{name: "host_ports 5901 with desktop", in: ws + "host_ports = [\"5901:/tmp/a.sock\"]\n" + on},
		{name: "host_ports 6080 without desktop", in: ws + "host_ports = [6080, 5901]\n"},
		{name: "proxy route 6080 with desktop", in: ws + "[workspaces.w.proxy]\napp = 6080\n" + on, wantErr: "6080"},
		{name: "proxy route 5901 with desktop", in: ws + "[workspaces.w.proxy]\napp = 5901\n" + on},
		{name: "proxy route 6080 with defaults desktop", in: defOn + ws + "[workspaces.w.proxy]\napp = 6080\n", wantErr: "6080"},
		{name: "proxy route 6080 without desktop", in: ws + "[workspaces.w.proxy]\napp = 6080\n"},
		{name: "proxy route 5901 with desktop disabled", in: defOn + ws + "[workspaces.w.proxy]\napp = 5901\n" + off},
		{name: "defaults host_ports 6080 with desktop override", in: "[defaults]\nhost_ports = [6080]\n" + ws + on, wantErr: "6080"},

		{name: "chrome", in: ws + on + "chrome = true\n"},
		{name: "chrome with version", in: ws + on + "chrome = true\nchrome_version = \"158.0.8127.107\"\n"},
		{name: "chrome from defaults", in: "[defaults.desktop]\nenable = true\nchrome = true\n" + ws},
		{name: "chrome version in workspace, chrome in defaults", in: "[defaults.desktop]\nenable = true\nchrome = true\n" + ws + "[workspaces.w.desktop]\nchrome_version = \"158.0.8127.107\"\n"},
		{name: "chrome without desktop", in: ws + "[workspaces.w.desktop]\nchrome = true\n", wantErr: `workspace "w": desktop.chrome requires desktop.enable = true`},
		{name: "chrome with desktop explicitly off", in: ws + off + "chrome = true\n", wantErr: `workspace "w": desktop.chrome requires desktop.enable = true`},
		{name: "chrome false without desktop", in: ws + "[workspaces.w.desktop]\nchrome = false\n"},
		{name: "defaults chrome without defaults desktop", in: "[defaults.desktop]\nchrome = true\n" + ws, wantErr: "defaults: desktop.chrome requires desktop.enable = true"},
		{name: "defaults chrome, workspace disables the desktop", in: "[defaults.desktop]\nenable = true\nchrome = true\n" + ws + off},
		{name: "chrome_version without desktop", in: ws + "[workspaces.w.desktop]\nchrome_version = \"158.0.8127.107\"\n", wantErr: `workspace "w": desktop.chrome_version requires desktop.enable = true`},
		{name: "chrome_version without chrome", in: ws + on + "chrome_version = \"158.0.8127.107\"\n", wantErr: `workspace "w": desktop.chrome_version requires desktop.chrome = true`},
		{name: "chrome_version with chrome off", in: ws + on + "chrome = false\nchrome_version = \"158.0.8127.107\"\n", wantErr: "desktop.chrome_version requires desktop.chrome = true"},
		{name: "defaults chrome_version without chrome", in: "[defaults.desktop]\nenable = true\nchrome_version = \"158.0.8127.107\"\n" + ws, wantErr: "defaults: desktop.chrome_version requires desktop.chrome = true"},
		{name: "chrome_version stable", in: ws + on + "chrome = true\nchrome_version = \"stable\"\n", wantErr: `invalid desktop.chrome_version "stable": must be an exact four-part version such as 158.0.8127.107`},
		{name: "chrome_version three parts", in: ws + on + "chrome = true\nchrome_version = \"158.0.8127\"\n", wantErr: "desktop.chrome_version"},
		{name: "chrome_version suffix", in: ws + on + "chrome = true\nchrome_version = \"158.0.8127.107-1\"\n", wantErr: "desktop.chrome_version"},
		{name: "chrome_version v prefix", in: ws + on + "chrome = true\nchrome_version = \"v158.0.8127.107\"\n", wantErr: "desktop.chrome_version"},
		{name: "defaults chrome_version stable", in: "[defaults.desktop]\nenable = true\nchrome = true\nchrome_version = \"beta\"\n" + ws, wantErr: `defaults: invalid desktop.chrome_version "beta"`},
		{name: "ports publish 9222 with chrome", in: ws + "ports = [9222]\n" + on + "chrome = true\n", wantErr: "9222"},
		{name: "host_ports 9222 with chrome", in: ws + "host_ports = [9222]\n" + on + "chrome = true\n", wantErr: "host_ports guest port 9222 is reserved for the desktop Chrome"},
		{name: "host_ports guest 9222 mapped with chrome", in: ws + "host_ports = [\"9222:9333\"]\n" + on + "chrome = true\n", wantErr: "9222"},
		{name: "host_ports 9222 with desktop but no chrome", in: ws + "host_ports = [9222]\n" + on},
		{name: "host_ports 9222 without desktop", in: ws + "host_ports = [9222]\n"},
		{name: "host_ports host 9222 is fine with chrome", in: ws + "host_ports = [\"9333:9222\"]\n" + on + "chrome = true\n"},
		{name: "proxy route 9222 with chrome", in: ws + "[workspaces.w.proxy]\napp = 9222\n" + on + "chrome = true\n", wantErr: "port 9222 is reserved for the desktop Chrome"},
		{name: "proxy route 9222 without chrome", in: ws + "[workspaces.w.proxy]\napp = 9222\n" + on},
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

func TestDesktopLegacyEnableDesktop(t *testing.T) {
	const ws = "[workspaces.w]\npaths = [\"/home/u/p\"]\n"
	tests := []struct {
		name        string
		in          string
		wantEnable  bool
		wantChrome  bool
		wantWarning string
		wantErr     string
	}{
		{name: "defaults", in: "[defaults]\nenable_desktop = true\n" + ws, wantEnable: true, wantWarning: "[defaults]: enable_desktop is deprecated; use [defaults.desktop] enable instead"},
		{name: "workspace", in: ws + "enable_desktop = true\n", wantEnable: true, wantWarning: "[workspaces.w]: enable_desktop is deprecated; use [workspaces.w.desktop] enable instead"},
		{name: "workspace false over defaults table", in: "[defaults.desktop]\nenable = true\n" + ws + "enable_desktop = false\n", wantWarning: "[workspaces.w]: enable_desktop is deprecated"},
		{name: "workspace with chrome in its table", in: ws + "enable_desktop = true\n[workspaces.w.desktop]\nchrome = true\n", wantEnable: true, wantChrome: true, wantWarning: "[workspaces.w]: enable_desktop is deprecated"},
		{name: "defaults with workspace chrome", in: "[defaults]\nenable_desktop = true\n" + ws + "[workspaces.w.desktop]\nchrome = true\n", wantEnable: true, wantChrome: true, wantWarning: "[defaults]: enable_desktop is deprecated"},
		{name: "workspace sets both", in: ws + "enable_desktop = true\n[workspaces.w.desktop]\nenable = true\n", wantErr: "enable_desktop and [workspaces.w.desktop] enable are both set; keep only [workspaces.w.desktop] enable"},
		{name: "defaults set both", in: "[defaults]\nenable_desktop = false\n[defaults.desktop]\nenable = true\n" + ws, wantErr: "enable_desktop and [defaults.desktop] enable are both set; keep only [defaults.desktop] enable"},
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
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("Validate error = %v, want exactly %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate: %v", err)
			}
			enable, chrome := ResolveDesktop(cfg.Defaults.DesktopSettings(), cfg.Workspaces["w"].DesktopSettings())
			if enable != tt.wantEnable || chrome != tt.wantChrome {
				t.Errorf("ResolveDesktop = (%v, %v), want (%v, %v)", enable, chrome, tt.wantEnable, tt.wantChrome)
			}
			warnings := strings.Join(DeprecationWarnings(&cfg), "\n")
			if !strings.Contains(warnings, tt.wantWarning) {
				t.Errorf("DeprecationWarnings = %q, want %q", warnings, tt.wantWarning)
			}
		})
	}
}

func TestDesktopWorkspaceNameIsDNSLabel(t *testing.T) {
	const on = "[workspaces.%s.desktop]\nenable = true\n"
	tests := []struct {
		name    string
		ws      string
		desktop bool
		wantErr bool
	}{
		{name: "edge hyphen without desktop or proxy", ws: "-a"},
		{name: "edge hyphen with desktop", ws: "-a", desktop: true, wantErr: true},
		{name: "long name with desktop", ws: strings.Repeat("a", 64), desktop: true, wantErr: true},
		{name: "63 name with desktop", ws: strings.Repeat("a", 63), desktop: true},
		{name: "valid with desktop", ws: "my-ws", desktop: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			in := "[workspaces." + tt.ws + "]\npaths = [\"/home/u/p\"]\n"
			if tt.desktop {
				in += strings.ReplaceAll(on, "%s", tt.ws)
			}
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
	for _, want := range []string{"# [defaults.desktop]", "# [workspaces.default.desktop]"} {
		if n := strings.Count(defaultConfigContent, want); n != 1 {
			t.Errorf("default config has %d %q lines, want 1", n, want)
		}
	}
	for _, want := range []string{"# chrome = false", "# enable = false"} {
		if n := strings.Count(defaultConfigContent, want); n != 2 {
			t.Errorf("default config has %d %q lines, want 2 (defaults and workspace)", n, want)
		}
	}
	if strings.Contains(defaultConfigContent, "enable_desktop") {
		t.Error("default config documents the deprecated enable_desktop key")
	}
}
