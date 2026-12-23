//go:build darwin || linux

package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

// fakeToken builds a token of the given prefix that the secret formats
// match, so that the test source holds no token-shaped literal.
func fakeToken(prefix string, n int) string {
	return prefix + strings.Repeat("a1B2", n)[:n]
}

func TestScanData(t *testing.T) {
	t.Parallel()
	pem := "-----BEGIN OPENSSH " + "PRIVATE KEY-----\n" + strings.Repeat("QUJD", 20) + "\n-----END OPENSSH PRIVATE KEY-----\n"
	tests := []struct {
		name string
		file string
		kind scanKind
		data string
		want []string // "line: what" of every finding
	}{
		{
			name: "literal API key in JSON",
			file: "opencode.json",
			kind: agentSecretScan,
			data: "{\n  \"provider\": {\"x\": {\"options\": {\"apiKey\": \"abc123def456ghi\"}}}\n}\n",
			want: []string{"2: the key provider.x.options.apiKey has a literal secret value"},
		},
		{
			name: "references are not secrets",
			file: "opencode.jsonc",
			kind: agentSecretScan,
			data: "{\n  // keys\n  \"apiKey\": \"{env:API_KEY}\",\n  \"token\": \"${GITHUB_TOKEN}\",\n  \"password\": \"{file:~/.secrets/pw}\",\n" +
				"  \"api_key\": \"OPENAI_API_KEY\",\n  \"secret\": \"your-api-key-here\",\n  \"headers\": {\"Authorization\": \"Bearer {env:TOKEN}\"}\n}\n",
		},
		{
			name: "header and MCP environment values",
			file: "mcp.json",
			kind: agentSecretScan,
			data: "{\"mcpServers\": {\"x\": {\n\"headers\": {\"Authorization\": \"Bearer abc123def456ghi\", \"X-Api-Version\": \"2023-06-01\"},\n" +
				"\"env\": {\"DB\": \"s3cr3tValue99\", \"PATH\": \"/usr/bin:/opt/x1\", \"HOME_URL\": \"https://example.com/v1\"}}}}\n",
			want: []string{
				"2: the key mcpServers.x.headers.Authorization has a literal secret value",
				"3: the key mcpServers.x.env.DB has a literal secret value",
			},
		},
		{
			name: "tokens hidden by JSON escapes",
			file: "opencode.json",
			kind: agentSecretScan,
			data: "{\n  \"url\": \"https:\\/\\/bot:p4ssw0rd9@example.com\\/mcp\",\n  \"command\": [\"x\", \"--token\",\n    \"" +
				strings.Replace(fakeToken("ghp_", 36), "_", `\u005f`, 1) + "\"]\n}\n",
			want: []string{"2: holds a password in a URL", "4: holds a GitHub token"},
		},
		{
			name: "one finding per line",
			file: "settings.json",
			kind: agentSecretScan,
			data: "{\"env\": {\"GITHUB_TOKEN\": \"" + fakeToken("ghp_", 36) + "\"}}\n",
			want: []string{"1: the key env.GITHUB_TOKEN has a literal secret value"},
		},
		{
			name: "token formats in any file",
			file: "AGENTS.md",
			kind: agentSecretScan,
			data: "# rules\nuse " + fakeToken("sk-ant-api03-", 30) + "\nclone https://bot:p4ssw0rd9@git.example.com/x.git\n" +
				"glab " + fakeToken("glpat-", 20) + "\n" + "AKIA" + "ABCDEFGH12345678\n" + pem,
			want: []string{
				"2: holds a Anthropic API key",
				"3: holds a password in a URL",
				"4: holds a GitLab token",
				"5: holds a AWS access key ID",
				"6: holds a private key",
			},
		},
		{
			name: "documented formats without a secret",
			file: "AGENTS.md",
			kind: agentSecretScan,
			data: "Keys start with sk-ant- and look like -----BEGIN OPENSSH " + "PRIVATE KEY-----.\nUse https://user:${TOKEN}@host and Bearer $TOKEN.\n",
		},
		{
			name: "JSON keys are not checked outside JSON",
			file: "notes.md",
			kind: agentSecretScan,
			data: "\"apiKey\": \"abc123def456ghi\"\n",
		},
		{
			name: "TOML keys, nested arrays and inline tables",
			file: "profile.toml",
			kind: agentSecretScan,
			data: "name = \"x\"\napi_key_env_var = \"MISTRAL_API_KEY\"\n[[providers]]\nname = \"a\"\napi_key = \"abc123def456ghi\"\n" +
				"[[providers.models]]\nextra_headers = { \"X-API-Key\" = \"abc123def456ghi\", \"X-Api-Version\" = \"2023-06-01\" }\n" +
				"[[mcp_servers]]\nenv = { DB = \"s3cr3tValue99\", PATH = \"/usr/bin:/opt/x1\" }\nargs = [[\"x\"], [{ token = \"abc123def456ghi\" }]]\n",
			want: []string{
				"0: the key mcp_servers[0].args[1][0].token has a literal secret value",
				"0: the key mcp_servers[0].env.DB has a literal secret value",
				"0: the key providers[0].api_key has a literal secret value",
				"0: the key providers[0].models[0].extra_headers.X-API-Key has a literal secret value",
			},
		},
		{
			name: "TOML references and placeholders are not secrets",
			file: "profile.toml",
			kind: agentSecretScan,
			data: "[[providers]]\napi_key = \"${MISTRAL_API_KEY}\"\ntoken = \"your-api-key-here\"\nextra_headers = { \"X-API-Key\" = \"$MISTRAL_API_KEY\" }\n",
		},
		{
			name: "TOML token hidden by an escape",
			file: "profile.toml",
			kind: agentSecretScan,
			data: "[[prompts]]\ntext = \"use " + strings.Replace(fakeToken("ghp_", 36), "_", `\u005f`, 1) + "\"\n",
			want: []string{"0: the key prompts[0].text holds a GitHub token"},
		},
		{
			name: "TOML token in the raw text keeps its line",
			file: "profile.toml",
			kind: agentSecretScan,
			data: "name = \"x\"\ntext = \"use " + fakeToken("ghp_", 36) + "\"\n",
			want: []string{"2: holds a GitHub token"},
		},
		{
			name: "malformed TOML cannot be checked",
			file: "profile.toml",
			kind: agentSecretScan,
			data: "api_key = abc123def456ghi\n",
			want: []string{"0: is not valid TOML, so jailoc cannot check it for secrets"},
		},
		{
			name: "TOML keys are not checked outside TOML",
			file: "notes.md",
			kind: agentSecretScan,
			data: "api_key = \"abc123def456ghi\"\n",
		},
		{
			name: "Git credential variables",
			file: ".gitconfig",
			kind: gitSecretScan,
			data: "[user]\n\tname = A\n[http \"https://git.example.com\"]\n\textraHeader = Authorization: Basic abc\n" +
				"[credential]\n\thelper = store\n[alias]\n\tp = !git push https://bot:p4ssw0rd9@git.example.com/x.git\n",
			want: []string{
				"4: the Git variable http.extraheader holds a credential",
				"8: the Git variable alias.p holds a password in a URL",
			},
		},
		{
			name: "token continued on the next line",
			file: ".gitconfig",
			kind: gitSecretScan,
			data: "[user]\n\tname = A\n[alias]\n\tt = !echo " + fakeToken("ghp_", 36)[:12] + "\\\n" + fakeToken("ghp_", 36)[12:] + "\n\tname = B\n",
			want: []string{"4: the Git variable alias.t holds a GitHub token"},
		},
		{
			name: "token in a file that a Git variable references",
			file: "commit-template",
			kind: gitFileSecretScan,
			data: "{\"apiKey\": \"abc123def456ghi\"}\n" + fakeToken("ghp_", 36) + "\n",
			want: []string{"2: holds a GitHub token"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			for _, f := range scanData(tt.file, []byte(tt.data), tt.kind, isJSONFile(tt.file)) {
				got = append(got, strconv.Itoa(f.line)+": "+f.what)
				if f.git != (tt.kind != agentSecretScan) {
					t.Errorf("finding %v: git = %t", f, f.git)
				}
			}
			if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
				t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

// stageWorkspaceSnapshots stages the snapshots of ws as the start does.
func stageWorkspaceSnapshots(t *testing.T, ws *workspace.Resolved) error {
	t.Helper()
	snapshots, err := vmSnapshots(ws, nil)
	if err != nil {
		t.Fatalf("vmSnapshots: %v", err)
	}
	_, err = stageSnapshots(t.Context(), ws, t.TempDir(), snapshots, "")
	return err
}

// TestStageSnapshotsSecretsBlock checks that a secret in the imported Git or
// agent configuration fails the start with every finding and the ways to
// fix it, and that configured snapshots are not checked.
func TestStageSnapshotsSecretsBlock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	write := func(rel, content string) {
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".config/opencode/opencode.json", "{\n  \"provider\": {\"x\": {\"options\": {\"apiKey\": \"abc123def456ghi\"}}}\n}\n")
	write(".config/opencode/AGENTS.md", "# rules\n")
	write(".config/opencode/auth.json", "{\"token\": \"abc123def456ghi\"}\n") // not imported
	write(".gitconfig", "[user]\n\tname = A\n[alias]\n\tp = !git push https://bot:p4ssw0rd9@git.example.com/x.git\n")

	resolve := func(t *testing.T, ws config.Workspace) *workspace.Resolved {
		t.Helper()
		ws.Agent = "opencode"
		r, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": ws}}, "w")
		if err != nil {
			t.Fatalf("workspace.Resolve: %v", err)
		}
		return r
	}

	err := stageWorkspaceSnapshots(t, resolve(t, config.Workspace{}))
	if err == nil {
		t.Fatal("stageSnapshots: no error, want the secrets to block the start")
	}
	msg := err.Error()
	for _, want := range []string{
		`workspace "w": the host configuration that jailoc copies into the VM holds what looks like secrets`,
		"~/.config/opencode/opencode.json:2: the key provider.x.options.apiKey has a literal secret value",
		"~/.gitconfig:4: the Git variable alias.p holds a password in a URL",
		"[workspaces.w.secrets.env.API_KEY]",
		`"{env:API_KEY}"`,
		"[workspaces.w.agents.opencode]",
		"import_config = [\n",
		"        ]\n        import_config_extra = []\n",
		`"~/.config/opencode/AGENTS.md",`,
		"import_agent_config = false",
		`snapshots = ["~/.config/opencode/opencode.json:~/.config/opencode/opencode.json"]`,
		"git_config_keys = [\n            \"user.name\",\n            \"user.email\",",
		"git_config = false",
		"Then run the command again.",
	} {
		assertContains(t, msg, want)
	}
	for _, leak := range []string{"abc123def456ghi", "p4ssw0rd9", "auth.json", `"~/.config/opencode/opencode.json",`, `"alias.*"`} {
		if strings.Contains(msg, leak) {
			t.Errorf("error contains %q:\n%s", leak, msg)
		}
	}

	// Leaving the files out, or naming them in snapshots, lets the start go on.
	for name, ws := range map[string]config.Workspace{
		"keys and import_config narrowed": {
			GitConfigKeys: []string{"user.*"},
			Agents:        map[string]config.AgentSettings{"opencode": {ImportConfig: []string{"~/.config/opencode/AGENTS.md"}}},
		},
		"configured snapshots are not checked": {
			GitConfigKeys: []string{"user.*"},
			Snapshots:     []string{"~/.config/opencode/opencode.json:~/.config/opencode/opencode.json"},
		},
	} {
		if err := stageWorkspaceSnapshots(t, resolve(t, ws)); err != nil {
			t.Errorf("%s: stageSnapshots: %v", name, err)
		}
	}
}

// TestStageSnapshotsVibeProfileSecrets checks that the TOML profiles of the
// imported Vibe configuration go through the structured secret check on the
// real import path: a literal key blocks the start without printing the
// value, a malformed profile blocks it too, and references and placeholders
// pass.
func TestStageSnapshotsVibeProfileSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	gitOff := false
	ws, err := workspace.Resolve(&config.Config{
		Defaults:   config.Defaults{GitConfig: &gitOff},
		Workspaces: map[string]config.Workspace{"w": {Agent: "vibe"}},
	}, "w")
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(home, ".vibe", "agents", "reviewer.toml")
	if err := os.MkdirAll(filepath.Dir(profile), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(profile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("[[mcp_servers]]\nname = \"x\"\nextra_headers = { \"X-API-Key\" = \"abc123def456ghi\" }\n")
	err = stageWorkspaceSnapshots(t, ws)
	if err == nil {
		t.Fatal("stageSnapshots: no error, want the inline table secret to block the start")
	}
	assertContains(t, err.Error(), "~/.vibe/agents/reviewer.toml: the key mcp_servers[0].extra_headers.X-API-Key has a literal secret value")
	if strings.Contains(err.Error(), "abc123def456ghi") {
		t.Errorf("error contains the secret value:\n%s", err)
	}

	write("[[mcp_servers]]\nname = \"x\"\nextra_headers = { \"X-API-Key\" = abc123def456ghi }\n")
	err = stageWorkspaceSnapshots(t, ws)
	if err == nil {
		t.Fatal("stageSnapshots: no error, want the malformed profile to block the start")
	}
	assertContains(t, err.Error(), "~/.vibe/agents/reviewer.toml: is not valid TOML, so jailoc cannot check it for secrets")
	if strings.Contains(err.Error(), "abc123def456ghi") {
		t.Errorf("error contains the secret value:\n%s", err)
	}

	write("[[mcp_servers]]\nname = \"x\"\nextra_headers = { \"X-API-Key\" = \"${MCP_API_KEY}\" }\nenv = { MODE = \"/usr/bin\" }\n")
	if err := stageWorkspaceSnapshots(t, ws); err != nil {
		t.Errorf("stageSnapshots with references only: %v", err)
	}
}

// TestStageSnapshotsVibeProfileLink checks that a TOML profile that is a
// symbolic link gets the TOML checks for the file it leads to, whatever the
// name of that file, including a file in another imported directory, and
// that a file no TOML link leads to is not checked as TOML.
func TestStageSnapshotsVibeProfileLink(t *testing.T) {
	const profile = "[[mcp_servers]]\nname = \"x\"\nextra_headers = { \"X-API-Key\" = \"abc123def456ghi\" }\n"
	for _, tt := range []struct {
		name   string
		files  map[string]string
		target string // of ~/.vibe/agents/reviewer.toml
		want   string // empty: the start goes on
	}{
		{
			name:   "target in the same directory",
			files:  map[string]string{".vibe/agents/reviewer-source": profile},
			target: "reviewer-source",
			want:   "~/.vibe/agents/reviewer-source: the key mcp_servers[0].extra_headers.X-API-Key has a literal secret value",
		},
		{
			name:   "target in another imported directory",
			files:  map[string]string{".vibe/prompts/reviewer": profile},
			target: "../prompts/reviewer",
			want:   "~/.vibe/prompts/reviewer: the key mcp_servers[0].extra_headers.X-API-Key has a literal secret value",
		},
		{
			name:   "target that is not valid TOML",
			files:  map[string]string{".vibe/agents/reviewer-source": "api_key = abc123def456ghi\n"},
			target: "reviewer-source",
			want:   "~/.vibe/agents/reviewer-source: is not valid TOML, so jailoc cannot check it for secrets",
		},
		{
			name:   "target with references only",
			files:  map[string]string{".vibe/agents/reviewer-source": "[[mcp_servers]]\nextra_headers = { \"X-API-Key\" = \"${MCP_API_KEY}\" }\n"},
			target: "reviewer-source",
		},
		{
			name: "file that no TOML link leads to",
			files: map[string]string{
				".vibe/agents/reviewer-source": "[[mcp_servers]]\nname = \"x\"\n",
				".vibe/prompts/notes":          "api_key = \"abc123def456ghi\"\n",
			},
			target: "reviewer-source",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			writeHome(t, home, tt.files)
			if err := os.MkdirAll(filepath.Join(home, ".vibe", "agents"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tt.target, filepath.Join(home, ".vibe", "agents", "reviewer.toml")); err != nil {
				t.Fatal(err)
			}
			gitOff := false
			ws, err := workspace.Resolve(&config.Config{
				Defaults:   config.Defaults{GitConfig: &gitOff},
				Workspaces: map[string]config.Workspace{"w": {Agent: "vibe"}},
			}, "w")
			if err != nil {
				t.Fatal(err)
			}
			err = stageWorkspaceSnapshots(t, ws)
			if tt.want == "" {
				if err != nil {
					t.Errorf("stageSnapshots: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("stageSnapshots: %v\nwant %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "abc123def456ghi") {
				t.Errorf("error contains the secret value:\n%s", err)
			}
		})
	}
}

// TestStageSnapshotsVibeMixedLinks checks that a file that links with a JSON
// name and links with a TOML name lead to gets both structured checks,
// whether the links are in one imported directory or in two.
func TestStageSnapshotsVibeMixedLinks(t *testing.T) {
	const (
		tomlDocument = "[[mcp_servers]]\nextra_headers = { \"X-API-Key\" = \"abc123def456ghi\" }\n"
		jsonDocument = "{\"api_key\": \"abc123def456ghi\"}\n"
	)
	for _, tt := range []struct {
		name   string
		source string // relative to the home directory
		doc    string
		links  [][2]string // link, target, relative to the home directory
		want   string
	}{
		{
			name:   "TOML file, links in one directory",
			source: ".vibe/agents/source",
			doc:    tomlDocument,
			links:  [][2]string{{".vibe/agents/reviewer.toml", "source"}, {".vibe/agents/reviewer.json", "source"}},
			want:   "~/.vibe/agents/source: the key mcp_servers[0].extra_headers.X-API-Key has a literal secret value",
		},
		{
			name:   "JSON file, links in one directory",
			source: ".vibe/agents/source",
			doc:    jsonDocument,
			links:  [][2]string{{".vibe/agents/reviewer.toml", "source"}, {".vibe/agents/reviewer.json", "source"}},
			want:   "~/.vibe/agents/source:1: the key api_key has a literal secret value",
		},
		{
			name:   "TOML file, links in two directories",
			source: ".vibe/prompts/source",
			doc:    tomlDocument,
			links:  [][2]string{{".vibe/agents/reviewer.toml", "../prompts/source"}, {".vibe/prompts/reviewer.json", "source"}},
			want:   "~/.vibe/prompts/source: the key mcp_servers[0].extra_headers.X-API-Key has a literal secret value",
		},
		{
			name:   "JSON file, links in two directories",
			source: ".vibe/prompts/source",
			doc:    jsonDocument,
			links:  [][2]string{{".vibe/agents/reviewer.toml", "../prompts/source"}, {".vibe/prompts/reviewer.json", "source"}},
			want:   "~/.vibe/prompts/source:1: the key api_key has a literal secret value",
		},
		{
			name:   "TOML file, links in two directories the other way round",
			source: ".vibe/agents/source",
			doc:    tomlDocument,
			links:  [][2]string{{".vibe/agents/reviewer.toml", "source"}, {".vibe/prompts/reviewer.json", "../agents/source"}},
			want:   "~/.vibe/agents/source: the key mcp_servers[0].extra_headers.X-API-Key has a literal secret value",
		},
		{
			name:   "JSON file, links in two directories the other way round",
			source: ".vibe/agents/source",
			doc:    jsonDocument,
			links:  [][2]string{{".vibe/agents/reviewer.toml", "source"}, {".vibe/prompts/reviewer.json", "../agents/source"}},
			want:   "~/.vibe/agents/source:1: the key api_key has a literal secret value",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			writeHome(t, home, map[string]string{tt.source: tt.doc})
			for _, l := range tt.links {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(home, l[0])), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(l[1], filepath.Join(home, l[0])); err != nil {
					t.Fatal(err)
				}
			}
			gitOff := false
			ws, err := workspace.Resolve(&config.Config{
				Defaults:   config.Defaults{GitConfig: &gitOff},
				Workspaces: map[string]config.Workspace{"w": {Agent: "vibe"}},
			}, "w")
			if err != nil {
				t.Fatal(err)
			}
			err = stageWorkspaceSnapshots(t, ws)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("stageSnapshots: %v\nwant %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "abc123def456ghi") {
				t.Errorf("error contains the secret value:\n%s", err)
			}
		})
	}
}

// TestStageSnapshotsVibeProfileLinkChain checks that a TOML link whose chain
// is longer than jailoc follows blocks the start, as for JSON.
func TestStageSnapshotsVibeProfileLinkChain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeHome(t, home, map[string]string{".vibe/agents/profile": "name = \"x\"\n"})
	dir := filepath.Join(home, ".vibe", "agents")
	link := func(name, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	link("reviewer.toml", "l1")
	for i := 1; i < maxAliasHops; i++ {
		link(fmt.Sprintf("l%d", i), fmt.Sprintf("l%d", i+1))
	}
	link(fmt.Sprintf("l%d", maxAliasHops), "profile")
	gitOff := false
	ws, err := workspace.Resolve(&config.Config{
		Defaults:   config.Defaults{GitConfig: &gitOff},
		Workspaces: map[string]config.Workspace{"w": {Agent: "vibe"}},
	}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	want := fmt.Sprintf("~/.vibe/agents/reviewer.toml: is a chain of more than %d symbolic links", maxAliasHops)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("stageSnapshots: %v\nwant %q", err, want)
	}
}

// A file too large to check blocks the start instead of reaching the VM
// unchecked.
func TestStageSnapshotsSecretsUnscannable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), make([]byte, maxScanSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOff := false
	ws, err := workspace.Resolve(&config.Config{
		Defaults:   config.Defaults{GitConfig: &gitOff},
		Workspaces: map[string]config.Workspace{"w": {Agent: "claude"}},
	}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	if err == nil {
		t.Fatal("stageSnapshots: no error, want the large file to block the start")
	}
	assertContains(t, err.Error(), "~/.claude/CLAUDE.md: is larger than 8 MiB, so jailoc cannot check it for secrets")
	assertContains(t, err.Error(), "import_config = [\n            \"~/.claude/RTK.md\",")
}

// The check reads the staged copy, so a secret written to the host file
// after vmSnapshots still blocks the start, and the copy is removed.
func TestStageSnapshotsChecksStagedCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	file := filepath.Join(home, ".gemini", "GEMINI.md")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("# rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitOff := false
	ws, err := workspace.Resolve(&config.Config{
		Defaults:   config.Defaults{GitConfig: &gitOff},
		Workspaces: map[string]config.Workspace{"w": {Agent: "agy"}},
	}, "w")
	if err != nil {
		t.Fatal(err)
	}
	snapshots, err := vmSnapshots(ws, nil)
	if err != nil {
		t.Fatalf("vmSnapshots: %v", err)
	}
	if err := os.WriteFile(file, []byte("# rules\ntoken "+fakeToken("ghp_", 36)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	_, err = stageSnapshots(t.Context(), ws, state, snapshots, "")
	if err == nil {
		t.Fatal("stageSnapshots: no error, want the secret written after vmSnapshots to block the start")
	}
	assertContains(t, err.Error(), "~/.gemini/GEMINI.md:2: holds a GitHub token")
	entries, err := os.ReadDir(filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("staged snapshots left after the check failed: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(state, snapshotsStagingDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("staging directory left after the check failed: %v", err)
	}

	// A copy that passes the check is published and the staging directory,
	// which the guest cannot read, is removed.
	if err := os.WriteFile(file, []byte("# rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binds, err := stageSnapshots(t.Context(), ws, state, snapshots, "")
	if err != nil {
		t.Fatalf("stageSnapshots: %v", err)
	}
	gen := snapshotGeneration(binds)
	got, err := os.ReadFile(filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, gen, "0")) //nolint:gosec // G304: test temp path
	if err != nil || string(got) != "# rules\n" {
		t.Errorf("published snapshot = %q, %v; want the checked copy", got, err)
	}
	if _, err := os.Stat(filepath.Join(state, snapshotsStagingDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("staging directory left after publishing: %v", err)
	}
}
