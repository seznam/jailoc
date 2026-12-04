package agent

import "testing"

// TestReferencesAreCopied checks that every harness reads references only
// from files its built-in configuration copies.
func TestReferencesAreCopied(t *testing.T) {
	t.Parallel()
	for _, h := range All() {
		for _, r := range h.References {
			if !h.Copies(r.Path) {
				t.Errorf("%s: reference %s is not part of the copied configuration", h.Name, r.Path)
			}
		}
	}
}

func TestCopies(t *testing.T) {
	t.Parallel()
	opencode, _ := Lookup("opencode")
	claude, _ := Lookup("claude")
	tests := []struct {
		h    Harness
		rel  string
		want bool
	}{
		{opencode, ".config/opencode/opencode.jsonc", true},
		{opencode, ".config/opencode/skills/go/SKILL.md", true},
		{opencode, ".config/opencode/rules/go.md", false},
		{opencode, ".config/opencode/node_modules/x/package.json", false},
		{opencode, ".config/opencode", false},
		{claude, ".claude/CLAUDE.md", true},
		{claude, ".claude/rules/go.md", true},
		{claude, ".claude/.credentials.json", false},
		{claude, ".claude.json", false},
	}
	for _, tt := range tests {
		if got := tt.h.Copies(tt.rel); got != tt.want {
			t.Errorf("%s.Copies(%q) = %v, want %v", tt.h.Name, tt.rel, got, tt.want)
		}
	}
}
