package agent

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestIncludeMatch(t *testing.T) {
	t.Parallel()
	include := []string{"AGENTS.md", "agents", "skills/*/SKILL.md", "*.jsonc"}
	tests := []struct {
		rel              string
		included, inside bool
	}{
		{rel: "AGENTS.md", included: true},
		{rel: "agents", included: true},
		{rel: "agents/review.md", included: true},
		{rel: "opencode.jsonc", included: true},
		{rel: "skills", inside: true},
		{rel: "skills/go", inside: true},
		{rel: "skills/go/SKILL.md", included: true},
		{rel: "skills/go/notes.md"},
		{rel: "auth.json"},
		{rel: "agentsx"},
	}
	for _, tt := range tests {
		t.Run(tt.rel, func(t *testing.T) {
			t.Parallel()
			included, inside := IncludeMatch(include, tt.rel)
			if included != tt.included || inside != tt.inside {
				t.Errorf("IncludeMatch(%q) = %t, %t; want %t, %t", tt.rel, included, inside, tt.included, tt.inside)
			}
		})
	}
}

// TestWithImportConfigEveryHarness checks import_config against the
// configuration files of every built-in harness.
func TestWithImportConfigEveryHarness(t *testing.T) {
	t.Parallel()
	for _, h := range All() {
		t.Run(h.Name, func(t *testing.T) {
			t.Parallel()
			kept, err := h.WithImportConfig(nil, nil)
			if err != nil || !reflect.DeepEqual(kept.ConfigFiles, h.ConfigFiles) {
				t.Errorf("WithImportConfig(nil, nil) = %v, %v; want the built-in files", kept.ConfigFiles, err)
			}
			none, err := h.WithImportConfig([]string{}, nil)
			if err != nil || len(none.ConfigFiles) != 0 {
				t.Errorf("WithImportConfig([]) = %v, %v; want no files", none.ConfigFiles, err)
			}
			for _, cf := range h.ConfigFiles {
				got, err := h.WithImportConfig([]string{"~/" + cf.Path}, nil)
				if err != nil {
					t.Fatalf("WithImportConfig(~/%s): %v", cf.Path, err)
				}
				want := cf
				want.Include = nil
				if !reflect.DeepEqual(got.ConfigFiles, []ConfigFile{want}) {
					t.Errorf("WithImportConfig(~/%s) = %+v, want %+v", cf.Path, got.ConfigFiles, want)
				}
			}
			if _, err := h.WithImportConfig([]string{"~/.ssh/id_ed25519"}, nil); err == nil || !strings.Contains(err.Error(), "is not part of the configuration") {
				t.Errorf("WithImportConfig(~/.ssh/id_ed25519) error = %v, want an entry outside the configuration", err)
			}
		})
	}
}

func TestWithImportConfig(t *testing.T) {
	t.Parallel()
	claude, _ := Lookup("claude")
	opencode, _ := Lookup("opencode")
	tests := []struct {
		name    string
		h       Harness
		entries []string
		extra   []string
		want    []ConfigFile
		wantErr string
	}{
		{
			name:    "part of the OpenCode directory",
			h:       opencode,
			entries: []string{"~/.config/opencode/AGENTS.md", "~/.config/opencode/agents"},
			want:    []ConfigFile{{Path: ".config/opencode", Include: []string{"AGENTS.md", "agents"}, Exclude: []string{"node_modules", "service.json"}, Extra: map[string]string{"service.json": openCode2ServiceConfig}}},
		},
		{
			name:    "the whole OpenCode directory",
			h:       opencode,
			entries: []string{"~/.config/opencode"},
			want:    []ConfigFile{{Path: ".config/opencode", Exclude: []string{"node_modules", "service.json"}, Extra: map[string]string{"service.json": openCode2ServiceConfig}}},
		},
		{
			name:    "wildcard over Claude Code files",
			h:       claude,
			entries: []string{"~/.claude/*.md"},
			want:    []ConfigFile{{Path: ".claude/CLAUDE.md"}, {Path: ".claude/RTK.md"}},
		},
		{
			name:    "directory above the Claude Code files",
			h:       claude,
			entries: []string{"~/.claude"},
			want:    claude.ConfigFiles,
		},
		{
			name:    "inside a Claude Code directory",
			h:       claude,
			entries: []string{"~/.claude/skills/go"},
			want:    []ConfigFile{{Path: ".claude/skills", Include: []string{"go"}}},
		},
		{
			name:  "extra over the built-in OpenCode list",
			h:     opencode,
			extra: []string{"~/.config/opencode/dcp.jsonc"},
			want:  []ConfigFile{{Path: ".config/opencode", Include: append(slices.Clone(openCodeConfigInclude), "dcp.jsonc"), Exclude: []string{"node_modules", "service.json"}, Extra: map[string]string{"service.json": openCode2ServiceConfig}}},
		},
		{
			name:    "extra over import_config",
			h:       claude,
			entries: []string{"~/.claude/CLAUDE.md"},
			extra:   []string{"~/.claude/skills/go"},
			want:    []ConfigFile{{Path: ".claude/CLAUDE.md"}, {Path: ".claude/skills", Include: []string{"go"}}},
		},
		{
			name:    "extra over an empty import_config",
			h:       claude,
			entries: []string{},
			extra:   []string{"~/.claude/CLAUDE.md"},
			want:    []ConfigFile{{Path: ".claude/CLAUDE.md"}},
		},
		{name: "extra outside", h: claude, extra: []string{"~/.claude.json"}, wantErr: `import_config_extra: "~/.claude.json" is not part of the configuration`},
		{name: "relative entry", h: claude, entries: []string{".claude/CLAUDE.md"}, wantErr: "must be a path under the home directory"},
		{name: "parent element", h: claude, entries: []string{"~/../x"}, wantErr: "must be a path under the home directory"},
		{name: "bad pattern", h: claude, entries: []string{"~/.claude/[x"}, wantErr: "not a valid path element or pattern"},
		{name: "outside", h: claude, entries: []string{"~/.claude/.credentials.json"}, wantErr: `"~/.claude/.credentials.json" is not part of the configuration that jailoc imports for agent claude`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.h.WithImportConfig(tt.entries, tt.extra)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.ConfigFiles, tt.want) {
				t.Errorf("ConfigFiles = %+v, want %+v", got.ConfigFiles, tt.want)
			}
		})
	}
}
