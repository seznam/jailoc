package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestServicesTOML(t *testing.T) {
	t.Parallel()
	var ws Workspace
	in := `
[[services]]
name = "orca"
command = ["orca-ide", "serve", "--port", "6769"]

[[services]]
name = "dev"
command = ["npm", "run", "dev"]
`
	if _, err := toml.Decode(in, &ws); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := []Service{
		{Name: "orca", Command: []string{"orca-ide", "serve", "--port", "6769"}},
		{Name: "dev", Command: []string{"npm", "run", "dev"}},
	}
	if !slices.EqualFunc(ws.Services, want, func(a, b Service) bool {
		return a.Name == b.Name && slices.Equal(a.Command, b.Command)
	}) {
		t.Fatalf("Services = %+v, want %+v", ws.Services, want)
	}
}

func TestServicesValidation(t *testing.T) {
	ws := "[workspaces.w]\nbackend = \"vm\"\npaths = [\"/home/u/p\"]\n"
	svc := func(name, command string) string {
		return "[[workspaces.w.services]]\nname = " + name + "\ncommand = " + command + "\n"
	}
	tests := []struct {
		name    string
		in      string
		wantErr string
	}{
		{name: "valid", in: ws + svc(`"orca"`, `["orca-ide", "serve"]`) + svc(`"dev-2"`, `["npm"]`)},
		{name: "bad name", in: ws + svc(`"Orca"`, `["x"]`), wantErr: "invalid name"},
		{name: "name too long", in: ws + svc(`"`+strings.Repeat("a", 64)+`"`, `["x"]`), wantErr: "invalid name"},
		{name: "duplicate", in: ws + svc(`"a"`, `["x"]`) + svc(`"a"`, `["y"]`), wantErr: "listed twice"},
		{name: "no command", in: ws + svc(`"a"`, `[]`), wantErr: "must name a program"},
		{name: "empty program", in: ws + svc(`"a"`, `[""]`), wantErr: "must name a program"},
		{name: "nul", in: ws + svc(`"a"`, `["x", "a\u0000b"]`), wantErr: "NUL"},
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

func TestServicesLimit(t *testing.T) {
	t.Parallel()
	services := make([]Service, maxServices+1)
	for i := range services {
		services[i] = Service{Name: "s" + strings.Repeat("x", i), Command: []string{"x"}}
	}
	if err := validateServices(services); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("validateServices error = %v, want the limit", err)
	}
	if err := validateServices(services[:maxServices]); err != nil {
		t.Fatalf("validateServices: %v", err)
	}
}
