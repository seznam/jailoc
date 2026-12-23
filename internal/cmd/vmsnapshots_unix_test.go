//go:build darwin || linux

package cmd

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestVMSnapshotsGitConfigDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	gitconfig := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(gitconfig, []byte("[user]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ignore := filepath.Join(home, ".config", "git", "ignore")
	if err := os.MkdirAll(filepath.Dir(ignore), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ignore, []byte("*.swp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	guestIgnore := guestHome + "/.config/git/ignore"
	tests := []struct {
		name      string
		git       bool
		snapshots []string
		want      []string
		plain     string // destination whose copy is not generated
	}{
		{name: "git_config becomes snapshots", git: true, want: []string{gitconfig + ":" + guestGitConfig, ignore + ":" + guestIgnore}},
		{name: "git_config off", git: false},
		{name: "snapshot overrides git_config", git: true, snapshots: []string{"/data/team.gitconfig:" + guestGitConfig + ":ro"}, want: []string{"/data/team.gitconfig:" + guestGitConfig, ignore + ":" + guestIgnore}},
		{name: "removal drops git_config", git: true, snapshots: []string{":" + guestGitConfig + ":ro"}, want: []string{ignore + ":" + guestIgnore}},
		{name: "tilde destination overrides git_config", git: true, snapshots: []string{"/data/team.gitconfig:~/.gitconfig:ro"}, want: []string{"/data/team.gitconfig:" + guestGitConfig, ignore + ":" + guestIgnore}},
		{name: "directory snapshot replaces defaults inside", git: true, snapshots: []string{"/data/git:~/.config/git:ro"}, want: []string{gitconfig + ":" + guestGitConfig, "/data/git:" + guestHome + "/.config/git"}},
		{name: "directory snapshot binds before explicit child override", git: true, snapshots: []string{"/data/git:~/.config/git:ro", "/data/ignore:~/.config/git/ignore:ro"}, want: []string{gitconfig + ":" + guestGitConfig, "/data/git:" + guestHome + "/.config/git", "/data/ignore:" + guestIgnore}},
		{name: "snapshot of the default source copies it unchanged", git: true, snapshots: []string{"~/.gitconfig:~/.gitconfig:ro"}, want: []string{gitconfig + ":" + guestGitConfig, ignore + ":" + guestIgnore}, plain: guestGitConfig},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := vmSnapshots(&workspace.Resolved{Name: "w", GitConfig: tt.git, Snapshots: tt.snapshots}, nil)
			if err != nil {
				t.Fatalf("vmSnapshots: %v", err)
			}
			var pairs []string
			for _, m := range got {
				if m.Mode != "ro" {
					t.Fatalf("snapshot %v is not read-only", m)
				}
				pairs = append(pairs, m.Host+":"+m.Container)
				if generated := m.data != nil; generated != ((m.Host == gitconfig || m.Host == ignore) && m.Container != tt.plain) {
					t.Fatalf("snapshot %s generated = %v", m.Container, generated)
				}
			}
			if strings.Join(pairs, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("snapshots = %v, want %v", pairs, tt.want)
			}
		})
	}
}

func TestVMSnapshotsAgentConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeMD := filepath.Join(home, ".claude", "CLAUDE.md")
	skills := filepath.Join(home, ".claude", "skills")
	if err := os.MkdirAll(filepath.Join(skills, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeMD, []byte("# rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	guestMD := guestHome + "/.claude/CLAUDE.md"
	guestSkills := guestHome + "/.claude/skills"
	tests := []struct {
		name      string
		off       bool
		snapshots []string
		shares    []vm.Share
		want      []string
	}{
		{name: "existing files become snapshots", want: []string{claudeMD + ":" + guestMD, skills + ":" + guestSkills}},
		{name: "import_agent_config off", off: true},
		{name: "removal drops one file", snapshots: []string{":~/.claude/CLAUDE.md"}, want: []string{skills + ":" + guestSkills}},
		{name: "snapshot overrides a file", snapshots: []string{"/data/team.md:" + guestMD + ":ro"}, want: []string{"/data/team.md:" + guestMD, skills + ":" + guestSkills}},
		{name: "shared state directory skips them", shares: []vm.Share{{HostPath: "/p/claude", GuestPath: guestHome + "/.claude"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enabled := !tt.off
			gitOff := false
			ws, err := workspace.Resolve(&config.Config{
				Defaults: config.Defaults{GitConfig: &gitOff},
				Workspaces: map[string]config.Workspace{
					"w": {
						Agent:             "claude",
						ImportAgentConfig: &enabled,
						Snapshots:         tt.snapshots,
					},
				},
			}, "w")
			if err != nil {
				t.Fatalf("workspace.Resolve: %v", err)
			}
			got, err := vmSnapshots(ws, tt.shares)
			if err != nil {
				t.Fatalf("vmSnapshots: %v", err)
			}
			var pairs []string
			for _, m := range got {
				pairs = append(pairs, m.Host+":"+m.Container)
			}
			if strings.Join(pairs, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("snapshots = %v, want %v", pairs, tt.want)
			}
		})
	}
}

// The OpenCode configuration copy leaves out node_modules and host
// service.json, carries the .gitignore OpenCode would write unless the host
// directory has one, and disables the OpenCode 2 background service so
// non-standalone CLI commands do not fail with EROFS.
func TestStageAgentConfigDirectory(t *testing.T) {
	t.Parallel()
	for _, agentName := range []string{"opencode1", "opencode2"} {
		h, _ := agent.Lookup(agentName)
		for _, hostIgnore := range []string{"", "custom\n"} {
			home := t.TempDir()
			dir := filepath.Join(home, ".config", "opencode")
			if err := os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "opencode.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "service.json"), []byte(`{"password":"host-secret"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			wantIgnore := h.ConfigGitignore
			if hostIgnore != "" {
				wantIgnore = hostIgnore
				if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(hostIgnore), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			snapshots := agentConfigSnapshots(h, home, nil)
			if len(snapshots) != 1 || snapshots[0].Container != h.ConfigDir {
				t.Fatalf("%s: snapshots = %v, want the config directory", agentName, snapshots)
			}
			state := t.TempDir()
			binds, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, snapshots, "")
			if err != nil {
				t.Fatalf("%s: stageSnapshots: %v", agentName, err)
			}
			staged := filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, snapshotGeneration(binds), "0")
			if _, err := os.Stat(filepath.Join(staged, "opencode.json")); err != nil {
				t.Fatalf("%s: config file not copied: %v", agentName, err)
			}
			if _, err := os.Stat(filepath.Join(staged, "node_modules")); !os.IsNotExist(err) {
				t.Fatalf("%s: node_modules copied: %v", agentName, err)
			}
			if got, _ := os.ReadFile(filepath.Join(staged, ".gitignore")); string(got) != wantIgnore { //nolint:gosec // G304: test file
				t.Fatalf("%s: .gitignore = %q, want %q", agentName, got, wantIgnore)
			}
			servicePath := filepath.Join(staged, "service.json")
			if agentName == "opencode2" {
				if got, err := os.ReadFile(servicePath); err != nil || string(got) != "{\"disabled\":true}\n" { //nolint:gosec // G304: test file
					t.Fatalf("%s: service.json = %q (err=%v), want %q", agentName, got, err, "{\"disabled\":true}\n")
				}
			} else if _, err := os.Stat(servicePath); !os.IsNotExist(err) {
				t.Fatalf("%s: host service.json copied: %v", agentName, err)
			}
		}
	}
}

// pi imports only the user-authored files of ~/.pi/agent: not auth.json
// (credentials), settings.json (pi writes it) or its sessions and trust
// decisions.
func TestAgentConfigSnapshotsPi(t *testing.T) {
	t.Parallel()
	h, _ := agent.Lookup("pi")
	home := t.TempDir()
	dir := filepath.Join(home, ".pi", "agent")
	imported := []string{"AGENTS.md", "SYSTEM.md", "APPEND_SYSTEM.md", "models.json", "keybindings.json", "mcp.json", "extensions/", "skills/", "prompts/", "themes/"}
	leftOut := []string{"auth.json", "settings.json", "trust.json", "models-store.json", "sessions/", "npm/"}
	for _, name := range append(slices.Clone(imported), leftOut...) {
		path := filepath.Join(dir, strings.TrimSuffix(name, "/"))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, s := range agentConfigSnapshots(h, home, nil) {
		got = append(got, s.Host+":"+s.Container)
	}
	var want []string
	for _, name := range imported {
		name = strings.TrimSuffix(name, "/")
		want = append(want, filepath.Join(dir, name)+":"+guestHome+"/.pi/agent/"+name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("snapshots = %v, want %v", got, want)
	}
}

func TestCheckSnapshots(t *testing.T) {
	t.Parallel()
	ws := &workspace.Resolved{Name: "w"}
	shares := []vm.Share{{HostPath: "/h/oc", GuestPath: "/home/agent/.config/opencode"}, {HostPath: "/p", GuestPath: "/src/project"}}
	tests := []struct {
		target    string
		wantError string
	}{
		{target: "/home/agent/.npmrc"},
		{target: "/home/agent/.config/gh"},
		{target: "/src/project/.env", wantError: "overlaps the shared path"},
		{target: "/home/agent/.config", wantError: "overlaps the shared path"},
		{target: "/src/project", wantError: "overlaps the shared path"},
		{target: guest.Dir + "/x", wantError: "reserved by jailoc"},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			t.Parallel()
			err := checkSnapshots(ws, []snapshot{{Mount: config.Mount{Host: "/h/x", Container: tt.target, Mode: "ro"}}}, shares)
			if tt.wantError == "" && err != nil {
				t.Fatalf("checkSnapshots: %v", err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("checkSnapshots error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestStageSnapshots(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	file := filepath.Join(src, "npmrc")
	if err := os.WriteFile(file, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(src, "gh")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "hosts.yml"), []byte("github.com"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub/hosts.yml", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	staged := filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir)
	stale := filepath.Join(staged, "stale")
	if err := os.MkdirAll(stale, 0o750); err != nil {
		t.Fatal(err)
	}

	binds, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, []snapshot{
		{Mount: config.Mount{Host: file, Container: "/home/agent/.npmrc", Mode: "ro"}},
		{Mount: config.Mount{Host: dir, Container: "/home/agent/.config/gh", Mode: "ro"}},
		{Mount: config.Mount{Host: file, Container: "/home/agent/.gitconfig", Mode: "ro"}, data: []byte("generated")},
	}, "")
	if err != nil {
		t.Fatalf("stageSnapshots: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale staged entry survived: %v", err)
	}
	gen := snapshotGeneration(binds)
	want := []guest.Snapshot{
		{Source: guest.SnapshotsDir + "/" + gen + "/0", Target: "/home/agent/.npmrc"},
		{Source: guest.SnapshotsDir + "/" + gen + "/1", Target: "/home/agent/.config/gh"},
		{Source: guest.SnapshotsDir + "/" + gen + "/2", Target: "/home/agent/.gitconfig"},
	}
	if gen == "" || !slices.Equal(binds, want) {
		t.Fatalf("binds = %v, want %v", binds, want)
	}
	genDir := filepath.Join(staged, gen)
	if got, _ := os.ReadFile(filepath.Join(genDir, "0")); string(got) != "token" { //nolint:gosec // G304: test file
		t.Fatalf("staged file = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(genDir, "1", "sub", "hosts.yml")); string(got) != "github.com" { //nolint:gosec // G304: test file
		t.Fatalf("staged nested file = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(genDir, "2")); string(got) != "generated" { //nolint:gosec // G304: test file
		t.Fatalf("staged generated file = %q", got)
	}
	if info, err := os.Stat(filepath.Join(genDir, "2")); err != nil || info.Mode().Perm()&0o444 != 0o444 {
		t.Fatalf("staged generated file must be readable by the guest agent: %v, %v", info, err)
	}
	if link, err := os.Readlink(filepath.Join(genDir, "1", "link")); err != nil || link != "sub/hosts.yml" {
		t.Fatalf("staged link = %q, %v", link, err)
	}

	// A child snapshot inside a directory snapshot is composed into the
	// staged directory even when the directory lacked that path.
	composedState := t.TempDir()
	composed, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, composedState, []snapshot{
		{Mount: config.Mount{Host: dir, Container: "/home/agent/.config/gh", Mode: "ro"}},
		{Mount: config.Mount{Host: file, Container: "/home/agent/.config/gh/extra/npmrc", Mode: "ro"}},
	}, "")
	if err != nil {
		t.Fatalf("stageSnapshots composed: %v", err)
	}
	if len(composed) != 1 || composed[0].Target != "/home/agent/.config/gh" {
		t.Fatalf("composed binds = %v, want single parent bind", composed)
	}
	if got, _ := os.ReadFile(filepath.Join(vm.GuestReadOnlyDir(composedState), snapshotsDir, snapshotGeneration(composed), "0", "extra", "npmrc")); string(got) != "token" { //nolint:gosec // G304: test file
		t.Fatalf("composed child file = %q, want token", got)
	}
	// A reload stages a new generation with the current content and keeps
	// the one the running guest binds.
	if err := os.WriteFile(file, []byte("rotated"), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, []snapshot{{Mount: config.Mount{Host: file, Container: "/home/agent/.npmrc", Mode: "ro"}}}, gen)
	if err != nil {
		t.Fatalf("stageSnapshots reload: %v", err)
	}
	next := snapshotGeneration(reloaded)
	if next == gen || len(reloaded) != 1 {
		t.Fatalf("reload binds = %v, previous generation %q", reloaded, gen)
	}
	if got, _ := os.ReadFile(filepath.Join(staged, next, "0")); string(got) != "rotated" { //nolint:gosec // G304: test file
		t.Fatalf("reloaded file = %q", got)
	}
	if _, err := os.Stat(genDir); err != nil {
		t.Fatalf("running generation removed: %v", err)
	}

	// The next reload removes generations nothing binds.
	if _, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, nil, next); err != nil {
		t.Fatalf("stageSnapshots empty: %v", err)
	}
	if _, err := os.Stat(genDir); !os.IsNotExist(err) {
		t.Fatalf("unused generation survived: %v", err)
	}

	if _, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, []snapshot{{Mount: config.Mount{Host: filepath.Join(src, "missing"), Container: "/home/agent/x", Mode: "ro"}}}, ""); err == nil {
		t.Fatal("missing source: want error")
	}
	if entries, _ := os.ReadDir(staged); len(entries) != 0 {
		t.Fatalf("failed staging left %v", entries)
	}
}

func TestStageSnapshotsDirectorySymlinkRoot(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		target func(string) string
	}{
		{name: "absolute", target: func(dir string) string { return dir }},
		{name: "relative", target: func(string) string { return "actual" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			src := t.TempDir()
			actual := filepath.Join(src, "actual")
			if err := os.Mkdir(actual, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(actual, "data"), []byte("copied"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("data", filepath.Join(actual, "nested-link")); err != nil {
				t.Fatal(err)
			}
			linked := filepath.Join(src, "linked")
			if err := os.Symlink(tt.target(actual), linked); err != nil {
				t.Fatal(err)
			}
			state := t.TempDir()
			binds, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, []snapshot{{Mount: config.Mount{Host: linked, Container: "/home/agent/data", Mode: "ro"}}}, "")
			if err != nil {
				t.Fatalf("stageSnapshots: %v", err)
			}
			staged := filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, snapshotGeneration(binds), "0")
			info, err := os.Lstat(staged)
			if err != nil {
				t.Fatalf("lstat staged root: %v", err)
			}
			if !info.IsDir() {
				t.Fatalf("staged root mode = %v, want directory", info.Mode())
			}
			content, err := os.ReadFile(filepath.Join(staged, "data")) //nolint:gosec // G304: staged snapshot inside t.TempDir
			if err != nil || string(content) != "copied" {
				t.Fatalf("staged content = %q, %v", content, err)
			}
			target, err := os.Readlink(filepath.Join(staged, "nested-link"))
			if err != nil || target != "data" {
				t.Fatalf("nested link = %q, %v", target, err)
			}
		})
	}
}

// TestAgentConfigSnapshotsImportConfig checks for every harness that the
// built-in allowlist copies only the listed files and that import_config
// narrows the copy to the files it names.
func TestAgentConfigSnapshotsImportConfig(t *testing.T) {
	t.Parallel()
	for _, h := range agent.All() {
		t.Run(h.Name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			write := func(rel string) {
				p := filepath.Join(home, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				content := "x"
				if isTOMLFile(rel) {
					content = "# x\n" // a TOML file that does not parse blocks the start
				}
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var unlisted []string
			for _, cf := range h.ConfigFiles {
				switch {
				case cf.Include != nil:
					write(cf.Path + "/AGENTS.md")
					write(cf.Path + "/auth.json")
					unlisted = append(unlisted, cf.Path+"/auth.json")
				case filepath.Ext(cf.Path) != "":
					write(cf.Path)
				default:
					write(cf.Path + "/a.md")
				}
			}
			// A file next to the listed ones is never copied.
			write(filepath.Dir(h.ConfigFiles[0].Path) + "/unlisted-secret.json")
			unlisted = append(unlisted, filepath.Dir(h.ConfigFiles[0].Path)+"/unlisted-secret.json")

			staged := func(h agent.Harness) []string {
				snapshots := agentConfigSnapshots(h, home, nil)
				state := t.TempDir()
				binds, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, snapshots, "")
				if err != nil {
					t.Fatalf("stageSnapshots: %v", err)
				}
				root := filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, snapshotGeneration(binds))
				var got []string
				for i, s := range snapshots {
					base := filepath.Join(root, strconv.Itoa(i))
					err := filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
						if err != nil || d.IsDir() {
							return err
						}
						rel, _ := filepath.Rel(base, p)
						got = append(got, strings.TrimPrefix(path.Join(s.Container, filepath.ToSlash(rel)), guestHome+"/"))
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				return got
			}

			all := staged(h)
			for _, u := range unlisted {
				if slices.Contains(all, u) {
					t.Errorf("built-in allowlist copied %s: %v", u, all)
				}
			}
			for _, cf := range h.ConfigFiles {
				if !slices.ContainsFunc(all, func(g string) bool { return g == cf.Path || strings.HasPrefix(g, cf.Path+"/") }) {
					t.Errorf("built-in allowlist did not copy %s: %v", cf.Path, all)
				}
			}

			first := h.ConfigFiles[0].Path
			narrow, err := h.WithImportConfig([]string{"~/" + first}, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, g := range staged(narrow) {
				if g != first && !strings.HasPrefix(g, first+"/") {
					t.Errorf("import_config [~/%s] copied %s", first, g)
				}
			}
		})
	}
}
