//go:build darwin || linux

package cmd

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/config"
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
			for _, f := range scanData(tt.file, []byte(tt.data), tt.kind) {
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

// TestVMSnapshotsSecretsBlock checks that a secret in the imported Git or
// agent configuration fails the start with every finding and the ways to
// fix it, and that configured snapshots are not checked.
func TestVMSnapshotsSecretsBlock(t *testing.T) {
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

	_, err := vmSnapshots(resolve(t, config.Workspace{}), nil)
	if err == nil {
		t.Fatal("vmSnapshots: no error, want the secrets to block the start")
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
		if _, err := vmSnapshots(resolve(t, ws), nil); err != nil {
			t.Errorf("%s: vmSnapshots: %v", name, err)
		}
	}
}

// A file too large to check blocks the start instead of reaching the VM
// unchecked.
func TestVMSnapshotsSecretsUnscannable(t *testing.T) {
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
	_, err = vmSnapshots(ws, nil)
	if err == nil {
		t.Fatal("vmSnapshots: no error, want the large file to block the start")
	}
	assertContains(t, err.Error(), "~/.claude/CLAUDE.md: is larger than 8 MiB, so jailoc cannot check it for secrets")
	assertContains(t, err.Error(), "import_config = [\n            \"~/.claude/RTK.md\",")
}
