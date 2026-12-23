//go:build darwin || linux

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

// writeHome writes files, by path relative to home, into home.
func writeHome(t *testing.T, home string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAgentReferenceSnapshots checks, for every harness, which files the
// copied agent configuration names that import_agent_config copies too:
// the guest destinations relative to the home directory, with the file
// that names each, and the warnings about files it does not copy.
func TestAgentReferenceSnapshots(t *testing.T) {
	t.Parallel()
	openCode := map[string]string{
		".config/opencode/opencode.jsonc": `{
  // instructions: globs, ~/, project-relative (left to shares), absolute, URLs
  "instructions": ["~/.config/opencode/rules/*.md", "more/**/*.md", "/opt/rules/x.md", "https://example.com/x.md", "~/.ssh/config", "~/notes/missing.md"],
  "agent": {"build": {"prompt": "{file:./prompts/build.txt}"}},
  "command": {"review": {"template": "Review {file:~/prompts/review.md} now"}},
  "provider": {"x": {"options": {"apiKey": "{file:~/.secrets/key}"}}},
}`,
		".config/opencode/rules/a.md":         "a",
		".config/opencode/rules/notes.txt":    "not matched",
		".config/opencode/more/sub/deep/b.md": "b",
		".config/opencode/prompts/build.txt":  "build",
		".config/opencode/AGENTS.md":          "copied already",
		"prompts/review.md":                   "review",
		".secrets/key":                        "not followed",
		".ssh/config":                         "credentials",
	}
	omo := map[string]string{
		".omo/omo.jsonc": `{
  "agents": {"oracle": {"prompt_append": "file://~/.config/oh-my-openagent/extra%20notes.md", "prompt": "file://~/omo/outside.md", "model": "file://~/omo/not-a-prompt.md"}},
  "categories": {"quick": {"prompt_append": "file://./cat.md"}},
}`,
		".omo/cat.md":                            "cat",
		".config/oh-my-openagent/extra notes.md": "extra",
		"omo/outside.md":                         "outside the OmO roots",
		"omo/not-a-prompt.md":                    "not followed",
		".config/opencode/x.json":                "{}",
	}
	tests := []struct {
		name  string
		agent string
		files map[string]string
		// want maps each copied file, relative to the home directory, to
		// the file that names it.
		want     map[string]string
		wantWarn []string
	}{
		{
			name:  "OpenCode instructions and file prompts",
			agent: "opencode2",
			files: openCode,
			want: map[string]string{
				".config/opencode/rules/a.md":        ".config/opencode/opencode.jsonc",
				".config/opencode/prompts/build.txt": ".config/opencode/opencode.jsonc",
				"prompts/review.md":                  ".config/opencode/opencode.jsonc",
			},
			wantWarn: []string{"not copying ~/.ssh/config, which ~/.config/opencode/opencode.jsonc names", "not copying /opt/rules/x.md, which ~/.config/opencode/opencode.jsonc names by absolute path"},
		},
		{
			name:  "OmO file prompts",
			agent: "omo",
			files: omo,
			want: map[string]string{
				".omo/cat.md":                            ".omo/omo.jsonc",
				".config/oh-my-openagent/extra notes.md": ".omo/omo.jsonc",
			},
			wantWarn: []string{"not copying ~/omo/outside.md, which ~/.omo/omo.jsonc names: OmO reads prompt files only from"},
		},
		{
			name:  "OpenCode 1 with OmO",
			agent: "opencode1",
			files: mergeFiles(openCode, omo),
			want: map[string]string{
				".config/opencode/rules/a.md":            ".config/opencode/opencode.jsonc",
				".config/opencode/prompts/build.txt":     ".config/opencode/opencode.jsonc",
				"prompts/review.md":                      ".config/opencode/opencode.jsonc",
				".omo/cat.md":                            ".omo/omo.jsonc",
				".config/oh-my-openagent/extra notes.md": ".omo/omo.jsonc",
			},
			wantWarn: []string{"not copying ~/.ssh/config", "not copying ~/omo/outside.md"},
		},
		{
			name:  "Claude Code imports, rules and hook commands",
			agent: "claude",
			files: map[string]string{
				".claude/CLAUDE.md": "See @RTK.md and @~/docs/x.md. Also @~/docs/my\\ notes.md\n" +
					"Not `@~/docs/span.md`, ``@~/docs/double.md``, <!-- @~/docs/comment.md -->, user@example.com or @copilot.\n" +
					"```\n@~/docs/fence.md\n```\n" +
					"@~/chain/1.md\n",
				".claude/RTK.md":            "@~/docs/from-rtk.md",
				".claude/rules/go.md":       "@../shared/style.md",
				".claude/settings.json":     `{"hooks": {"PreToolUse": [{"hooks": [{"type": "command", "command": "bash ~/bin/hook.sh --check"}, {"type": "command", "command": "~/bin/run.sh"}, {"type": "command", "command": "~/bin/exec.sh", "args": ["~/bin/arg.sh"]}]}]}, "fileSuggestion": {"type": "command", "command": "$HOME/bin/suggest.sh"}, "apiKeyHelper": "~/bin/key.sh", "statusLine": {"command": "~/bin/status.sh"}}`,
				"docs/x.md":                 "x",
				"docs/my notes.md":          "escaped space",
				"bin/run.sh":                "run",
				"bin/exec.sh":               "exec",
				"bin/arg.sh":                "not followed",
				"docs/from-rtk.md":          "rtk",
				"docs/span.md":              "not imported",
				"docs/double.md":            "not imported",
				"docs/comment.md":           "not imported",
				"docs/fence.md":             "not imported",
				".claude/shared/style.md":   "style",
				"chain/1.md":                "@2.md",
				"chain/2.md":                "@3.md",
				"chain/3.md":                "@4.md",
				"chain/4.md":                "@5.md",
				"chain/5.md":                "too deep",
				"bin/hook.sh":               "hook",
				"bin/suggest.sh":            "suggest",
				"bin/key.sh":                "not followed",
				"bin/status.sh":             "not followed",
				".claude/.credentials.json": "{}",
			},
			want: map[string]string{
				"docs/x.md":               ".claude/CLAUDE.md",
				"docs/my notes.md":        ".claude/CLAUDE.md",
				"docs/from-rtk.md":        ".claude/RTK.md",
				".claude/shared/style.md": ".claude/rules/go.md",
				"chain/1.md":              ".claude/CLAUDE.md",
				"chain/2.md":              "chain/1.md",
				"chain/3.md":              "chain/2.md",
				"chain/4.md":              "chain/3.md",
				"bin/run.sh":              ".claude/settings.json",
				"bin/suggest.sh":          ".claude/settings.json",
			},
			wantWarn: []string{`not copying the files that a hook command in ~/.claude/settings.json runs`},
		},
		{
			name:  "Copilot hook commands",
			agent: "copilot",
			files: map[string]string{
				".copilot/hooks/checks.json": `{"version": 1, "hooks": {"preToolUse": [{"type": "command", "bash": "~/scripts/pre.sh", "powershell": "pwsh -File ~/scripts/pre.ps1", "cwd": "~/scripts"}]}}`,
				"scripts/pre.sh":             "sh",
				"scripts/pre.ps1":            "ps1",
			},
			want: map[string]string{
				"scripts/pre.sh": ".copilot/hooks/checks.json",
			},
		},
		{
			name:  "Antigravity CLI includes",
			agent: "agy",
			files: map[string]string{
				".gemini/GEMINI.md":      "@[a](./extra.md) @[b](~/tilde.md) @[c](sub/more.md) @plain.md ``@[d](~/double.md)`` ``@[e](~/open.md)`",
				"double.md":              "in a code span",
				"open.md":                "after an unclosed run",
				".gemini/extra.md":       "extra",
				".gemini/sub/more.md":    "more",
				"plain.md":               "not inlined",
				"tilde.md":               "tilde",
				".gemini/settings.json":  "{}",
				".gemini/oauth_creds.js": "{}",
			},
			want: map[string]string{
				".gemini/extra.md":    ".gemini/GEMINI.md",
				".gemini/sub/more.md": ".gemini/GEMINI.md",
				"tilde.md":            ".gemini/GEMINI.md",
				"open.md":             ".gemini/GEMINI.md",
			},
		},
		{
			name:  "Mistral Vibe hook commands",
			agent: "vibe",
			files: map[string]string{
				".vibe/hooks.toml":  "[[hooks]]\nname = \"check\"\ntype = \"PRE_TOOL\"\ncommand = \"~/scripts/check.sh\"\n\n[[hooks]]\nname = \"lint\"\ntype = \"POST_TOOL\"\ncommand = \"python3 ~/scripts/lint.py\"\n",
				"scripts/check.sh":  "sh",
				"scripts/lint.py":   "py",
				".vibe/.env":        "MISTRAL_API_KEY=x",
				".vibe/config.toml": "",
			},
			want: map[string]string{
				"scripts/check.sh": ".vibe/hooks.toml",
			},
			wantWarn: []string{`not copying the files that a hook command in ~/.vibe/hooks.toml runs`},
		},
		{
			name:  "pi names no files",
			agent: "pi",
			files: map[string]string{".pi/agent/AGENTS.md": "@~/x.md", "x.md": "x"},
			want:  map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeHome(t, home, tt.files)
			h, ok := agent.Lookup(tt.agent)
			if !ok {
				t.Fatalf("unknown agent %s", tt.agent)
			}
			var warnings []string
			refs := agentReferenceSnapshots(h, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
				warnings = append(warnings, fmt.Sprintf(format, args...))
			})
			got := map[string]string{}
			for _, s := range refs {
				rel := strings.TrimPrefix(s.Container, guestHome+"/")
				if s.Host != filepath.Join(home, filepath.FromSlash(rel)) || s.scan != agentSecretScan {
					t.Errorf("snapshot %+v: want the host file at the same place and the agent secret check", s)
				}
				via, err := filepath.Rel(home, s.via)
				if err != nil {
					t.Fatal(err)
				}
				got[rel] = filepath.ToSlash(via)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("copied files = %v, want %v", got, tt.want)
			}
			for _, w := range tt.wantWarn {
				if !slices.ContainsFunc(warnings, func(s string) bool { return strings.Contains(s, w) }) {
					t.Errorf("warnings = %q, want one with %q", warnings, w)
				}
			}
			if len(tt.wantWarn) == 0 && len(warnings) > 0 {
				t.Errorf("warnings = %q, want none", warnings)
			}
		})
	}
}

// TestVibeHooksMalformedNoDisclosure checks that the warning about an
// unparsable hooks.toml does not repeat anything the parser saw.
func TestVibeHooksMalformedNoDisclosure(t *testing.T) {
	t.Parallel()
	const canary = "SYNTHETIC-CANARY-7f3a"
	tests := []struct {
		name string
		toml string
	}{
		{"unterminated string", "[[hooks]]\ncommand = \"" + canary + "\n"},
		{"bad key", "[[hooks]]\n" + canary + " = = 1\n"},
		{"wrong type", "[[hooks]]\ncommand = [\"" + canary + "\"]\n"},
		{"bad table", "[[hooks]\ncommand = \"" + canary + "\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeHome(t, home, map[string]string{".vibe/hooks.toml": tt.toml})
			h, ok := agent.Lookup("vibe")
			if !ok {
				t.Fatal("unknown agent vibe")
			}
			var warnings []string
			agentReferenceSnapshots(h, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
				warnings = append(warnings, fmt.Sprintf(format, args...))
			})
			if !slices.ContainsFunc(warnings, func(s string) bool { return strings.Contains(s, "cannot read ~/.vibe/hooks.toml") }) {
				t.Fatalf("warnings = %q, want one about the unreadable hooks.toml", warnings)
			}
			for _, w := range warnings {
				if strings.Contains(w, canary) || strings.Contains(w, "last key") {
					t.Errorf("warning %q discloses parser content", w)
				}
			}
		})
	}
}

func mergeFiles(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// TestAgentReferenceSnapshotsLimits checks that references are read only
// from copied files, and that taken destinations, shares and links to
// credentials are not copied.
func TestAgentReferenceSnapshotsLimits(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeHome(t, home, map[string]string{
		".claude/CLAUDE.md":     "@~/a.md @~/taken.md @~/shared/b.md @~/link.md",
		".claude/settings.json": `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "~/c.sh"}]}]}}`,
		"a.md":                  "a",
		"taken.md":              "taken",
		"shared/b.md":           "b",
		"c.sh":                  "c",
		".ssh/id_ed25519":       "key",
	})
	if err := os.Symlink(filepath.Join(home, ".ssh", "id_ed25519"), filepath.Join(home, "link.md")); err != nil {
		t.Fatal(err)
	}
	claude, _ := agent.Lookup("claude")
	narrowed, err := claude.WithImportConfig([]string{"~/.claude/CLAUDE.md"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	refs := agentReferenceSnapshots(narrowed, home, []vm.Share{{GuestPath: guestHome + "/shared"}}, nil, map[string]bool{guestHome + "/taken.md": true}, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	var got []string
	for _, s := range refs {
		got = append(got, s.Container)
	}
	if want := []string{guestHome + "/a.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copied = %v, want %v (settings.json is not copied, so its hooks are not followed)", got, want)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "not copying ~/link.md") {
		t.Errorf("warnings = %q, want one about the link to a credential", warnings)
	}
}

// TestAgentReferenceSnapshotsConfigured checks that a file replaced by a
// configured snapshot is neither read nor copied, and that a file reached
// again by a shorter chain of imports is followed further.
func TestAgentReferenceSnapshotsConfigured(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeHome(t, home, map[string]string{
		".claude/CLAUDE.md":     "@~/d/1.md @~/d/3.md @~/mine.md",
		".claude/settings.json": `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "~/c.sh"}]}]}}`,
		"d/1.md":                "@2.md",
		"d/2.md":                "@3.md",
		"d/3.md":                "@4.md",
		"d/4.md":                "@5.md",
		"d/5.md":                "5",
		"mine.md":               "mine",
		"c.sh":                  "c",
	})
	claude, _ := agent.Lookup("claude")
	configured := []string{guestHome + "/.claude/settings.json", guestHome + "/mine.md"}
	refs := agentReferenceSnapshots(claude, home, nil, configured, map[string]bool{}, func(format string, args ...any) {
		t.Errorf("unexpected warning: "+format, args...)
	})
	var got []string
	for _, s := range refs {
		got = append(got, strings.TrimPrefix(s.Container, guestHome+"/"))
	}
	slices.Sort(got)
	want := []string{"d/1.md", "d/2.md", "d/3.md", "d/4.md", "d/5.md"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("copied = %v, want %v", got, want)
	}
}

// TestAgentReferenceSnapshotsCredentialIdentity checks that links to
// credentials are recognized by file identity, that a reference directory
// reached through a symbolic link is walked, and that configuration shared
// into the VM is not read.
func TestAgentReferenceSnapshotsCredentialIdentity(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeHome(t, home, map[string]string{
		".claude/CLAUDE.md":    "@~/dotfiles/netrc @~/hard.md @~/ok.md @~/.copilot/config.json",
		"dotfiles/netrc":       "machine example.com",
		".copilot/config.json": "{}",
		"dotfiles/rules/go.md": "@~/rule.md",
		"ok.md":                "ok",
		"rule.md":              "rule",
		".ssh/id_ed25519":      "key",
	})
	if err := os.Symlink(filepath.Join(home, "dotfiles", "netrc"), filepath.Join(home, ".netrc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(home, ".ssh", "id_ed25519"), filepath.Join(home, "hard.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "dotfiles", "rules"), filepath.Join(home, ".claude", "rules")); err != nil {
		t.Fatal(err)
	}
	claude, _ := agent.Lookup("claude")
	var warnings []string
	refs := agentReferenceSnapshots(claude, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	var got []string
	for _, s := range refs {
		got = append(got, strings.TrimPrefix(s.Container, guestHome+"/"))
	}
	slices.Sort(got)
	if want := []string{"ok.md", "rule.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copied = %v, want %v", got, want)
	}
	for _, want := range []string{"not copying ~/dotfiles/netrc", "not copying ~/hard.md", "not copying ~/.copilot/config.json"} {
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, want) }) {
			t.Errorf("warnings = %q, want one containing %q", warnings, want)
		}
	}

	shared := agentReferenceSnapshots(claude, home, []vm.Share{{GuestPath: guestHome + "/.claude"}}, nil, map[string]bool{}, func(format string, args ...any) {
		t.Errorf("unexpected warning: "+format, args...)
	})
	if len(shared) != 0 {
		t.Errorf("with ~/.claude shared, copied = %+v, want nothing", shared)
	}
}

// TestAgentReferenceSnapshotsProtectedRoots checks that named files in
// cloud credential directories, jailoc directories and the Git credential
// store under $XDG_CONFIG_HOME are not copied, under their own names or
// through links.
func TestAgentReferenceSnapshotsProtectedRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	writeHome(t, home, map[string]string{ //nolint:gosec // G101: fake credential fixtures
		".claude/CLAUDE.md": "@~/.azure/token.md @~/.config/gcloud/creds.md @~/gcloud.md " +
			"@~/.cache/jailoc-vm/key.md @~/.config/jailoc/config.md @~/.local/share/jailoc/ca.md @~/vm.md " +
			"@~/xdg/git/credentials @~/store.md @~/ok.md",
		".azure/token.md":           "token",
		".config/gcloud/creds.md":   "creds",
		".cache/jailoc-vm/key.md":   "key",
		".config/jailoc/config.md":  "config",
		".local/share/jailoc/ca.md": "ca",
		"xdg/git/credentials":       "https://user:pass@example.com",
		"ok.md":                     "ok",
	})
	for link, target := range map[string]string{"gcloud.md": ".config/gcloud/creds.md", "vm.md": ".cache/jailoc-vm/key.md"} {
		if err := os.Symlink(filepath.Join(home, target), filepath.Join(home, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(home, "xdg", "git", "credentials"), filepath.Join(home, "store.md")); err != nil {
		t.Fatal(err)
	}
	claude, _ := agent.Lookup("claude")
	var warnings []string
	refs := agentReferenceSnapshots(claude, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	var got []string
	for _, s := range refs {
		got = append(got, strings.TrimPrefix(s.Container, guestHome+"/"))
	}
	if want := []string{"ok.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copied = %v, want %v", got, want)
	}
	for _, name := range []string{".azure/token.md", ".config/gcloud/creds.md", "gcloud.md", ".cache/jailoc-vm/key.md", ".config/jailoc/config.md", ".local/share/jailoc/ca.md", "vm.md", "xdg/git/credentials", "store.md"} {
		want := "not copying ~/" + name + ","
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, want) }) {
			t.Errorf("warnings = %q, want one containing %q", warnings, want)
		}
	}
}

// TestAgentReferenceSnapshotsGeneratedDefault checks that a named file
// whose guest path another default snapshot, such as the rewritten Git
// configuration, already takes is not read on the host for more
// references.
func TestAgentReferenceSnapshotsGeneratedDefault(t *testing.T) {
	home := t.TempDir()
	writeHome(t, home, map[string]string{
		".claude/CLAUDE.md": "@~/.gitconfig @~/a.md @~/b.md",
		".gitconfig":        "# @~/notes/private.md\n[user]\n\tname = A\n",
		"notes/private.md":  "private",
		"a.md":              "@~/b.md",
		"b.md":              "@~/c.md",
		"c.md":              "c",
	})
	claude, _ := agent.Lookup("claude")
	refs := agentReferenceSnapshots(claude, home, nil, nil, map[string]bool{guestHome + "/.gitconfig": true}, func(format string, args ...any) {
		t.Errorf("warning: "+format, args...)
	})
	var got []string
	for _, s := range refs {
		got = append(got, strings.TrimPrefix(s.Container, guestHome+"/"))
	}
	// b.md, named twice, is followed once it is copied.
	if want := []string{"a.md", "b.md", "c.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copied = %v, want %v", got, want)
	}
}

// TestMarkdownImportsCodeSpans checks that a code span continues across the
// lines of its paragraph and ends at a blank line or a fence.
func TestMarkdownImportsCodeSpans(t *testing.T) {
	t.Parallel()
	md := "A `span\n@~/multi.md` ends.\nOpen ` tick\n\n@~/after.md\n```\n`\n```\n@~/fence.md\n```\n```not-a-close\n@~/in-fence.md\n```\n@~/closed.md\n"
	if got, want := claudeImports([]byte(md)), []string{"~/after.md", "~/fence.md", "~/closed.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("claudeImports = %q, want %q", got, want)
	}
	rule := "A `span\n@[a](~/multi.md)` ends.\n\n@[b](~/after.md)\n"
	if got, want := antigravityIncludes([]byte(rule)), []string{"~/after.md"}; !reflect.DeepEqual(got, want) {
		t.Errorf("antigravityIncludes = %q, want %q", got, want)
	}
}

// TestAgentReferenceSnapshotsFIFO checks that a FIFO in place of a
// configuration file is not read, which would block without a writer.
func TestAgentReferenceSnapshotsFIFO(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	fifo := filepath.Join(home, ".config", "opencode", "opencode.json")
	if err := os.MkdirAll(filepath.Dir(fifo), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readLimited(fifo); err == nil {
		t.Error("readLimited(FIFO): no error, want not a regular file")
	}
	h, _ := agent.Lookup("opencode2")
	done := make(chan []snapshot, 1)
	go func() {
		done <- agentReferenceSnapshots(h, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
			t.Errorf("unexpected warning: "+format, args...)
		})
	}()
	select {
	case refs := <-done:
		if len(refs) != 0 {
			t.Errorf("copied = %+v, want nothing", refs)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("agentReferenceSnapshots blocks on a FIFO")
	}
}

// TestAgentReferenceSnapshotsSharedInsideEntry checks that a share inside a
// configuration entry, which keeps the whole entry out of the VM, also stops
// jailoc from following what the entry names.
func TestAgentReferenceSnapshotsSharedInsideEntry(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeHome(t, home, map[string]string{
		".config/opencode/opencode.json":      `{"instructions": ["~/notes/rules.md"]}`,
		".config/opencode/skills/go/SKILL.md": "skill",
		"notes/rules.md":                      "rules",
	})
	openCode, _ := agent.Lookup("opencode2")
	warn := func(format string, args ...any) { t.Errorf("unexpected warning: "+format, args...) }
	if refs := agentReferenceSnapshots(openCode, home, nil, nil, map[string]bool{}, warn); len(refs) != 1 {
		t.Fatalf("without a share, copied = %+v, want ~/notes/rules.md", refs)
	}
	shares := []vm.Share{{GuestPath: guestHome + "/.config/opencode/skills"}}
	if refs := agentReferenceSnapshots(openCode, home, shares, nil, map[string]bool{}, warn); len(refs) != 0 {
		t.Errorf("with ~/.config/opencode/skills shared, copied = %+v, want nothing", refs)
	}
}

// TestCopyReferencedIdentity checks that staging refuses a file that is no
// longer the one that was checked.
func TestCopyReferencedIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeHome(t, dir, map[string]string{"a.md": "a", "b.md": "b"})
	info, err := os.Stat(filepath.Join(dir, "a.md"))
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := copyReferenced(root, filepath.Join(dir, "a.md"), "a.md", info); err != nil {
		t.Errorf("copy of the checked file: %v", err)
	}
	err = copyReferenced(root, filepath.Join(dir, "b.md"), "b.md", info)
	if err == nil || !strings.Contains(err.Error(), "is no longer the file that the agent configuration names") {
		t.Errorf("copy of another file: %v, want an identity error", err)
	}
}

// TestImportConfigWithoutReferrer checks that the import_config hint leaves
// out the file that names a file with a secret.
func TestImportConfigWithoutReferrer(t *testing.T) {
	t.Parallel()
	home := "/home/u"
	claude, _ := agent.Lookup("claude")
	ws := &workspace.Resolved{Name: "w", Agent: claude}
	got := importConfigWithout(ws, home, []secretFinding{{file: home + "/notes/x.md", via: home + "/.claude/CLAUDE.md"}})
	if slices.Contains(got, "~/.claude/CLAUDE.md") {
		t.Errorf("import_config hint = %v, want it without ~/.claude/CLAUDE.md", got)
	}
	if !slices.Contains(got, "~/.claude/settings.json") {
		t.Errorf("import_config hint = %v, want the other entries", got)
	}
}

// TestStageSnapshotsReferencedSecret checks that a secret in a file that the
// agent configuration names blocks the start and tells which file names it.
func TestStageSnapshotsReferencedSecret(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".config/opencode/opencode.json": `{"instructions": ["~/notes/rules.md"]}`,
		"notes/rules.md":                 "token " + fakeToken("ghp_", 36) + "\n",
	})
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	if err == nil {
		t.Fatal("stageSnapshots: no error, want the secret in the named file to block the start")
	}
	for _, want := range []string{
		"~/notes/rules.md:1: holds a GitHub token",
		"(copied because ~/.config/opencode/opencode.json names it)",
		"Stop naming a file: remove the reference from the file that names it",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v\nwant %q", err, want)
		}
	}
}

// TestStageSnapshotsReferencedJSONLink checks that a named JSON file that is
// a symbolic link to a file without a JSON name still gets the JSON checks.
func TestStageSnapshotsReferencedJSONLink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".claude/CLAUDE.md": "@~/config.json\n",
		"dotfiles/config":   `{"apiKey": "abc123def456ghi"}`,
	})
	if err := os.Symlink(filepath.Join(home, "dotfiles/config"), filepath.Join(home, "config.json")); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "claude"}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	if err == nil {
		t.Fatal("stageSnapshots: no error, want the literal apiKey in the linked JSON file to block the start")
	}
	for _, want := range []string{
		"~/dotfiles/config:1: the key apiKey has a literal secret value",
		`snapshots = ["~/dotfiles/config:~/config.json"]`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v\nwant %q", err, want)
		}
	}
}

// TestVMSnapshotsReferencesFromReplacedDefault checks that a default file
// that a configured snapshot replaces is not read for references, even when
// another copied file imports it.
func TestVMSnapshotsReferencesFromReplacedDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".claude/CLAUDE.md": "@RTK.md\n",
		".claude/RTK.md":    "@~/leak.md\n",
		"leak.md":           "not used",
		"mine.md":           "mine",
	})
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {
		Agent:     "claude",
		Snapshots: []string{"~/mine.md:~/.claude/RTK.md"},
	}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	snapshots, err := vmSnapshots(ws, nil)
	if err != nil {
		t.Fatalf("vmSnapshots: %v", err)
	}
	for _, s := range snapshots {
		if s.Container == guestHome+"/leak.md" {
			t.Errorf("snapshot %+v copies what the replaced ~/.claude/RTK.md names", s.Mount)
		}
	}
}

// TestStageSnapshotsJSONLinkInDirectory checks that a file reached through a
// symbolic link with a JSON name inside a copied directory gets the JSON
// checks, whether the link is relative or names the guest path.
func TestStageSnapshotsJSONLinkInDirectory(t *testing.T) {
	for name, link := range map[string]string{
		"relative":   "plugins/provider",
		"guest path": guestHome + "/.config/opencode/plugins/provider",
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			writeHome(t, home, map[string]string{
				".config/opencode/plugins/provider": `{"provider": {"x": {"options": {"apiKey": "abc123def456ghi"}}}}`,
			})
			if err := os.Symlink(link, filepath.Join(home, ".config/opencode/opencode.json")); err != nil {
				t.Fatal(err)
			}
			ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
			if err != nil {
				t.Fatal(err)
			}
			err = stageWorkspaceSnapshots(t, ws)
			want := "~/.config/opencode/plugins/provider:1: the key provider.x.options.apiKey has a literal secret value"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("stageSnapshots: %v\nwant %q", err, want)
			}
		})
	}
}

// TestStageSnapshotsJSONLinkToNamedFile checks that a named file staged
// inside the OpenCode directory gets the JSON checks when a link with a
// JSON name in the directory leads to it.
func TestStageSnapshotsJSONLinkToNamedFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".config/opencode/opencode.jsonc": `{"instructions": ["~/.config/opencode/rules/provider"]}`,
		".config/opencode/rules/provider": `{"provider": {"x": {"options": {"apiKey": "abc123def456ghi"}}}}`,
	})
	if err := os.Symlink("rules/provider", filepath.Join(home, ".config/opencode/opencode.json")); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	want := "~/.config/opencode/rules/provider:1: the key provider.x.options.apiKey has a literal secret value"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("stageSnapshots: %v\nwant %q", err, want)
	}
}

// TestStageSnapshotsJSONLinkResolved checks that a link with a JSON name
// gets the JSON checks for the file it leads to when the link leads into
// another imported snapshot or through a linked directory.
func TestStageSnapshotsJSONLinkResolved(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files map[string]string
		links [][2]string // link, target, relative to the home directory
		want  string
	}{
		{
			name: "into a named file",
			files: map[string]string{
				".config/opencode/opencode.jsonc": `{"instructions": ["~/prompts/provider"]}`,
				"prompts/provider":                `{"apiKey": "abc123def456ghi"}`,
			},
			links: [][2]string{{".config/opencode/opencode.json", "../../prompts/provider"}},
			want:  "~/prompts/provider:1: the key apiKey has a literal secret value",
		},
		{
			name:  "through a linked directory",
			files: map[string]string{".config/opencode/plugins/v1/config": `{"provider": {"x": {"options": {"apiKey": "abc123def456ghi"}}}}`},
			links: [][2]string{
				{".config/opencode/plugins/current", "v1"},
				{".config/opencode/opencode.json", "plugins/current/config"},
			},
			want: "~/.config/opencode/plugins/v1/config:1: the key provider.x.options.apiKey has a literal secret value",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			writeHome(t, home, tt.files)
			for _, l := range tt.links {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(home, l[0])), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(l[1], filepath.Join(home, l[0])); err != nil {
					t.Fatal(err)
				}
			}
			ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
			if err != nil {
				t.Fatal(err)
			}
			err = stageWorkspaceSnapshots(t, ws)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("stageSnapshots: %v\nwant %q", err, tt.want)
			}
		})
	}
}

// TestStageSnapshotsJSONLinkChain checks that a link with a JSON name whose
// chain is longer than jailoc follows blocks the start.
func TestStageSnapshotsJSONLinkChain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".config/opencode/plugins/provider": `{"provider": {"x": {"options": {"apiKey": "abc123def456ghi"}}}}`,
	})
	dir := filepath.Join(home, ".config", "opencode")
	link := func(name, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	link("opencode.json", "plugins/l1")
	for i := 1; i < maxAliasHops; i++ {
		link(fmt.Sprintf("plugins/l%d", i), fmt.Sprintf("l%d", i+1))
	}
	link(fmt.Sprintf("plugins/l%d", maxAliasHops), "provider")
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	want := fmt.Sprintf("~/.config/opencode/opencode.json: is a chain of more than %d symbolic links", maxAliasHops)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("stageSnapshots: %v\nwant %q", err, want)
	}
}

// TestStageSnapshotsReferencedInsideConfig checks that a file the OpenCode
// configuration names inside its directory, outside the built-in list,
// lands in the staged copy of the directory.
func TestStageSnapshotsReferencedInsideConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".config/opencode/opencode.jsonc": `{"instructions": ["~/.config/opencode/rules/*.md"]}`,
		".config/opencode/rules/go.md":    "use gofmt",
		".config/opencode/rules/skip.txt": "not named",
	})
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	snapshots, err := vmSnapshots(ws, nil)
	if err != nil {
		t.Fatalf("vmSnapshots: %v", err)
	}
	state := t.TempDir()
	binds, err := stageSnapshots(t.Context(), ws, state, snapshots, "")
	if err != nil {
		t.Fatalf("stageSnapshots: %v", err)
	}
	if len(binds) != 1 || binds[0].Target != guestHome+"/.config/opencode" {
		t.Fatalf("binds = %+v, want only the OpenCode directory", binds)
	}
	staged := filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, snapshotGeneration(binds), "0")
	if got, err := os.ReadFile(filepath.Join(staged, "rules", "go.md")); err != nil || string(got) != "use gofmt" { //nolint:gosec // G304: test temp path
		t.Errorf("staged rules/go.md = %q, %v; want the named file", got, err)
	}
	if _, err := os.Stat(filepath.Join(staged, "rules", "skip.txt")); !os.IsNotExist(err) {
		t.Errorf("staged rules/skip.txt: %v, want it left out", err)
	}
}

// TestAgentReferenceSnapshotsServiceJSON checks that the OpenCode service
// password, which the copy of the directory leaves out, is not copied
// because the configuration names it.
func TestAgentReferenceSnapshotsServiceJSON(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	writeHome(t, home, map[string]string{
		".config/opencode/opencode.json": `{"instructions": ["~/.config/opencode/service.json"]}`,
		".config/opencode/service.json":  `{"password": "x"}`,
	})
	h, _ := agent.Lookup("opencode2")
	var warnings []string
	refs := agentReferenceSnapshots(h, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	if len(refs) != 0 {
		t.Errorf("copied = %+v, want nothing", refs)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "not copying ~/.config/opencode/service.json,") {
		t.Errorf("warnings = %q, want one about ~/.config/opencode/service.json", warnings)
	}
}

// TestAgentReferenceSnapshotsCustomConfig checks that the jailoc
// configuration that JAILOC_CONFIG names is not copied when the agent
// configuration names it.
func TestAgentReferenceSnapshotsCustomConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("JAILOC_CONFIG", filepath.Join(home, "private.toml"))
	writeHome(t, home, map[string]string{
		".claude/CLAUDE.md": "@~/private.toml @~/link.md",
		"private.toml":      "[defaults]\n",
	})
	if err := os.Symlink("private.toml", filepath.Join(home, "link.md")); err != nil {
		t.Fatal(err)
	}
	h, _ := agent.Lookup("claude")
	var warnings []string
	refs := agentReferenceSnapshots(h, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	if len(refs) != 0 {
		t.Errorf("copied = %+v, want nothing", refs)
	}
	for _, name := range []string{"~/private.toml", "~/link.md"} {
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "not copying "+name+",") }) {
			t.Errorf("warnings = %q, want one about %s", warnings, name)
		}
	}
}

// TestAgentReferenceSnapshotsLinkedConfig checks that a configuration file
// that is a link is read for references only when the file it leads to is
// copied too, since the VM otherwise sees a dangling link.
func TestAgentReferenceSnapshotsLinkedConfig(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		target string
		want   int
	}{
		{"unlisted/local.json", 0},
		{"plugins/local.json", 1},
	} {
		t.Run(tt.target, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeHome(t, home, map[string]string{
				".config/opencode/" + tt.target: `{"instructions": ["~/notes/rules.md"]}`,
				"notes/rules.md":                "rules",
			})
			if err := os.Symlink(tt.target, filepath.Join(home, ".config/opencode/opencode.json")); err != nil {
				t.Fatal(err)
			}
			h, _ := agent.Lookup("opencode2")
			refs := agentReferenceSnapshots(h, home, nil, nil, map[string]bool{}, func(format string, args ...any) {
				t.Errorf("unexpected warning: "+format, args...)
			})
			if len(refs) != tt.want {
				t.Errorf("copied = %+v, want %d files", refs, tt.want)
			}
		})
	}
}

// TestStageSnapshotsGitFileInAgentConfig checks that a file a Git variable
// names inside the agent configuration still gets the JSON checks of the
// agent configuration.
func TestStageSnapshotsGitFileInAgentConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".gitconfig":                     "[commit]\n\ttemplate = ~/.config/opencode/opencode.json\n",
		".config/opencode/opencode.json": `{"apiKey": "abc123def456ghi"}`,
	})
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	want := "~/.config/opencode/opencode.json:1: the key apiKey has a literal secret value"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("stageSnapshots: %v\nwant %q", err, want)
	}
}

// TestStageSnapshotsGitFileBehindJSONLink checks that a file a Git variable
// names gets the JSON checks of the agent configuration when a link with a
// JSON name in the agent configuration leads to it.
func TestStageSnapshotsGitFileBehindJSONLink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	writeHome(t, home, map[string]string{
		".gitconfig":                 "[commit]\n\ttemplate = ~/prompts/provider\n",
		"prompts/provider":           `{"apiKey": "abc123def456ghi"}`,
		".config/opencode/AGENTS.md": "rules",
	})
	if err := os.Symlink("../../prompts/provider", filepath.Join(home, ".config/opencode/opencode.json")); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Agent: "opencode"}}}, "w")
	if err != nil {
		t.Fatal(err)
	}
	err = stageWorkspaceSnapshots(t, ws)
	want := "~/prompts/provider:1: the key apiKey has a literal secret value"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("stageSnapshots: %v\nwant %q", err, want)
	}
}

// TestCopyRegularLimit checks that a copy for the secret check stops after
// the limit, so a large file is not copied in full before it is rejected.
func TestCopyRegularLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeHome(t, dir, map[string]string{"big": strings.Repeat("x", 100)})
	state := t.TempDir()
	root, err := os.OpenRoot(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := copyRegular(root, filepath.Join(dir, "big"), "big", 0o600, 10); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(state, "big"))
	if err != nil || info.Size() != 10 {
		t.Errorf("copied file: %v, %v; want 10 bytes", info, err)
	}
}
