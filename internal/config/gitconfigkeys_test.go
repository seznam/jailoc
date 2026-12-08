package config

import (
	"strings"
	"testing"
)

func TestValidateGitConfigKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		patterns []string
		wantErr  string
	}{
		{name: "built-in list", patterns: DefaultGitConfigKeys},
		{name: "empty", patterns: []string{}},
		{name: "subsection and wildcards", patterns: []string{"url.https://example.com/.insteadOf", "user.*", "*.name", "co?e.[a-z]*"}},
		{name: "no key", patterns: []string{"user"}, wantErr: `invalid entry "user"`},
		{name: "empty section", patterns: []string{".name"}, wantErr: `invalid entry ".name"`},
		{name: "empty key", patterns: []string{"user."}, wantErr: `invalid entry "user."`},
		{name: "bad pattern", patterns: []string{"user.[name"}, wantErr: `invalid entry "user.[name"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateGitConfigKeys(tt.patterns)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateGitConfigKeys(%q) = %v", tt.patterns, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateGitConfigKeys(%q) = %v, want error containing %q", tt.patterns, err, tt.wantErr)
			}
		})
	}
}

func TestGitConfigKeyAllowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		patterns     []string
		section, key string
		want         bool
	}{
		{name: "exact, other case", patterns: []string{"user.signingKey"}, section: "user", key: "signingkey", want: true},
		{name: "subsection ignored", patterns: []string{"gpg.ssh.allowedSignersFile"}, section: "gpg", key: "allowedsignersfile", want: true},
		{name: "section wildcard", patterns: []string{"alias.*"}, section: "alias", key: "co", want: true},
		{name: "other key", patterns: []string{"user.name"}, section: "user", key: "email"},
		{name: "other section", patterns: []string{"alias.*"}, section: "credential", key: "helper"},
		{name: "empty list", patterns: []string{}, section: "user", key: "name"},
		{name: "default has no credentials", patterns: DefaultGitConfigKeys, section: "credential", key: "helper"},
		{name: "default has no extra header", patterns: DefaultGitConfigKeys, section: "http", key: "extraheader"},
		{name: "default has identity", patterns: DefaultGitConfigKeys, section: "user", key: "email", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := GitConfigKeyAllowed(tt.patterns, tt.section, tt.key); got != tt.want {
				t.Fatalf("GitConfigKeyAllowed(%q, %q, %q) = %v, want %v", tt.patterns, tt.section, tt.key, got, tt.want)
			}
		})
	}
}

func TestValidateAllowlists(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name: "valid lists",
			cfg: Config{
				Defaults: Defaults{
					GitConfigKeys: []string{"user.*"},
					Agents:        map[string]AgentSettings{"claude": {ImportConfig: []string{"~/.claude/*.md"}}},
				},
				Workspaces: map[string]Workspace{"w": {
					GitConfigKeys: []string{},
					Agents:        map[string]AgentSettings{"opencode": {ImportConfig: []string{"~/.config/opencode/opencode.json"}}},
				}},
			},
		},
		{
			name:    "defaults git_config_keys",
			cfg:     Config{Defaults: Defaults{GitConfigKeys: []string{"user"}}},
			wantErr: `defaults: git_config_keys: invalid entry "user"`,
		},
		{
			name:    "workspace git_config_keys",
			cfg:     Config{Workspaces: map[string]Workspace{"w": {GitConfigKeys: []string{"user."}}}},
			wantErr: `workspace "w": git_config_keys: invalid entry "user."`,
		},
		{
			name:    "import_config outside the harness configuration",
			cfg:     Config{Workspaces: map[string]Workspace{"w": {Agents: map[string]AgentSettings{"claude": {ImportConfig: []string{"~/.ssh/id_ed25519"}}}}}},
			wantErr: `agents.claude: import_config: "~/.ssh/id_ed25519" is not part of the configuration`,
		},
		{
			name: "import_config of a derived agent uses its harness",
			cfg: Config{Defaults: Defaults{Agents: map[string]AgentSettings{
				"opus": {From: "claude", ImportConfig: []string{"~/.config/opencode"}},
			}}},
			wantErr: `agents.opus: import_config: "~/.config/opencode" is not part of the configuration`,
		},
		{
			name:    "import_config_extra outside the harness configuration",
			cfg:     Config{Workspaces: map[string]Workspace{"w": {Agents: map[string]AgentSettings{"opencode": {ImportConfigExtra: []string{"~/.local/share/opencode/auth.json"}}}}}},
			wantErr: `agents.opencode: import_config_extra: "~/.local/share/opencode/auth.json" is not part of the configuration`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := Validate(&tt.cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}
