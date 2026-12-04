package workspace_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestResolveValidWorkspace(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/home/user/projects"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	if resolved.Name != "default" {
		t.Fatalf("name mismatch: got %q", resolved.Name)
	}
	if resolved.Port != 4096 {
		t.Fatalf("port mismatch: got %d", resolved.Port)
	}
	if len(resolved.Paths) != 1 || resolved.Paths[0] != "/home/user/projects" {
		t.Fatalf("paths mismatch: got %#v", resolved.Paths)
	}
}

func TestResolveFilteredDNS(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Defaults: config.Defaults{Network: &config.Network{FilteredDNS: new(true), DNSUpstream: "10.20.30.53", DNSBlockedZones: []string{"internal"}}},
		Workspaces: map[string]config.Workspace{
			"inherited": {Paths: []string{"/data/inherited"}},
			"disabled":  {Paths: []string{"/data/disabled"}, Network: &config.Network{FilteredDNS: new(false)}},
			"custom":    {Paths: []string{"/data/custom"}, Network: &config.Network{DNSUpstream: "192.0.2.53", DNSBlockedZones: []string{"corp.example.com"}}},
		},
	}
	for name, want := range map[string]struct {
		enabled  bool
		upstream string
		zone     string
	}{
		"inherited": {true, "10.20.30.53", "internal"},
		"disabled":  {false, "10.20.30.53", "internal"},
		"custom":    {true, "192.0.2.53", "corp.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resolved, err := workspace.Resolve(cfg, name)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolved.FilteredDNS != want.enabled || resolved.DNSUpstream != want.upstream ||
				len(resolved.DNSBlockedZones) != 1 || resolved.DNSBlockedZones[0] != want.zone {
				t.Fatalf("DNS policy = enabled:%v upstream:%q zones:%v, want %+v", resolved.FilteredDNS, resolved.DNSUpstream, resolved.DNSBlockedZones, want)
			}
		})
	}
}

func TestResolveNonexistentWorkspace(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{},
	}

	_, err := workspace.Resolve(cfg, "nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent workspace")
	}
	if !strings.Contains(err.Error(), "nonexistent") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveFromCWDMatches(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/home/user/projects"},
			},
		},
	}

	resolved, matchedPath, err := workspace.ResolveFromCWD(cfg, "/home/user/projects/foo")
	if err != nil {
		t.Fatalf("ResolveFromCWD returned error: %v", err)
	}
	if resolved.Name != "default" {
		t.Fatalf("workspace mismatch: got %q", resolved.Name)
	}
	if matchedPath != "/home/user/projects" {
		t.Fatalf("matched path mismatch: got %q", matchedPath)
	}
}

func TestResolveFromCWDNoMatch(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/home/user/projects"},
			},
		},
	}

	_, _, err := workspace.ResolveFromCWD(cfg, "/home/user/unrelated")
	if err == nil {
		t.Fatal("expected no match error")
	}
	if !strings.Contains(err.Error(), "no matching workspace") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResolveFromCWD(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		cfg             *config.Config
		cwd             string
		wantWorkspace   string
		wantMatchedPath string
		wantErrContains string
	}{
		{
			name: "overlapping paths uses longest prefix",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"broad": {
						Paths: []string{"/a/b"},
					},
					"specific": {
						Paths: []string{"/a/b/c"},
					},
				},
			},
			cwd:             "/a/b/c/d",
			wantWorkspace:   "specific",
			wantMatchedPath: "/a/b/c",
		},
		{
			name: "multiple paths per workspace picks longest matched path",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"multi": {
						Paths: []string{"/a/b", "/a/b/c/d"},
					},
				},
			},
			cwd:             "/a/b/c/d/e",
			wantWorkspace:   "multi",
			wantMatchedPath: "/a/b/c/d",
		},
		{
			name: "equal depth match is ambiguous",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"beta": {
						Paths: []string{"/a/b"},
					},
					"alpha": {
						Paths: []string{"/a/b"},
					},
				},
			},
			cwd:             "/a/b/c",
			wantErrContains: "directory /a/b/c matches workspaces alpha, beta; choose one with -w",
		},
		{
			name: "deeper match wins over an ambiguous shallower one",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"x-claude":   {Paths: []string{"/a/b"}},
					"x-opencode": {Paths: []string{"/a/b"}},
					"inner":      {Paths: []string{"/a/b/c"}},
				},
			},
			cwd:             "/a/b/c/d",
			wantWorkspace:   "inner",
			wantMatchedPath: "/a/b/c",
		},
		{
			name: "segment count wins over string length",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"long-name": {
						Paths: []string{"/a/bb"},
					},
					"deep": {
						Paths: []string{"/a/b/c"},
					},
				},
			},
			cwd:             "/a/b/c/d",
			wantWorkspace:   "deep",
			wantMatchedPath: "/a/b/c",
		},
		{
			name: "single match no overlap unchanged",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"alpha": {
						Paths: []string{"/x/y"},
					},
					"beta": {
						Paths: []string{"/a/b"},
					},
				},
			},
			cwd:             "/x/y/z",
			wantWorkspace:   "alpha",
			wantMatchedPath: "/x/y",
		},
		{
			name: "no-match",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"default": {
						Paths: []string{"/home/user/projects"},
					},
				},
			},
			cwd:             "/unrelated/path",
			wantErrContains: "no matching workspace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			resolved, matchedPath, err := workspace.ResolveFromCWD(tt.cfg, tt.cwd)

			if tt.wantErrContains != "" {
				if err == nil {
					t.Fatalf("expected error containing %q", tt.wantErrContains)
				}
				if !strings.Contains(err.Error(), tt.wantErrContains) {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}

			if err != nil {
				t.Fatalf("ResolveFromCWD returned error: %v", err)
			}
			if resolved.Name != tt.wantWorkspace {
				t.Fatalf("workspace mismatch: got %q want %q", resolved.Name, tt.wantWorkspace)
			}
			if matchedPath != tt.wantMatchedPath {
				t.Fatalf("matched path mismatch: got %q want %q", matchedPath, tt.wantMatchedPath)
			}
		})
	}
}

func TestPortAllocationAlphabetical(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"zebra": {},
			"alpha": {},
		},
	}

	if got := workspace.PortForWorkspace(cfg, "alpha"); got != 4096 {
		t.Fatalf("alpha port mismatch: got %d", got)
	}
	if got := workspace.PortForWorkspace(cfg, "zebra"); got != 4097 {
		t.Fatalf("zebra port mismatch: got %d", got)
	}
}

func TestPortAllocationSingleDefault(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {},
		},
	}

	if got := workspace.PortForWorkspace(cfg, "default"); got != 4096 {
		t.Fatalf("default port mismatch: got %d", got)
	}
}

func TestTildeExpansionInPaths(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir failed: %v", err)
	}
	want, err := filepath.Abs(filepath.Join(home, "projects"))
	if err != nil {
		t.Fatalf("Abs failed: %v", err)
	}

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"~/projects"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if len(resolved.Paths) != 1 || resolved.Paths[0] != want {
		t.Fatalf("tilde expansion mismatch: got %#v want %q", resolved.Paths, want)
	}
}

func TestPathWithSpaces(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir failed: %v", err)
	}
	want, err := filepath.Abs(filepath.Join(home, "My Projects", "foo"))
	if err != nil {
		t.Fatalf("Abs failed: %v", err)
	}

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"~/My Projects/foo"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if len(resolved.Paths) != 1 || resolved.Paths[0] != want {
		t.Fatalf("space path expansion mismatch: got %#v want %q", resolved.Paths, want)
	}
}

func TestBuildContextExpanded(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir failed: %v", err)
	}
	want, err := filepath.Abs(filepath.Join(home, "my-build"))
	if err != nil {
		t.Fatalf("Abs failed: %v", err)
	}

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				BuildContext: "~/my-build",
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if resolved.BuildContext != want {
		t.Fatalf("build context mismatch: got %q want %q", resolved.BuildContext, want)
	}
}

func TestBuildContextEmpty(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				BuildContext: "",
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if resolved.BuildContext != "" {
		t.Fatalf("expected empty build context, got %q", resolved.BuildContext)
	}
}

func TestCWDSubdirectoryMatches(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/home/user/projects"},
			},
		},
	}

	resolved, _, err := workspace.ResolveFromCWD(cfg, "/home/user/projects/deep/subdir")
	if err != nil {
		t.Fatalf("ResolveFromCWD returned error: %v", err)
	}
	if resolved.Name != "default" {
		t.Fatalf("workspace mismatch: got %q", resolved.Name)
	}
}

func TestCWDDoesNotMatchPrefix(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/home/user/projects"},
			},
		},
	}

	_, _, err := workspace.ResolveFromCWD(cfg, "/home/user/projectsother")
	if err == nil {
		t.Fatal("expected no match error for prefix-only path")
	}
}

func TestMatchesCWD(t *testing.T) {
	t.Parallel()

	ws := &workspace.Resolved{Paths: []string{"/home/user/projects"}}
	if !workspace.MatchesCWD(ws, "/home/user/projects/x") {
		t.Fatal("expected subdirectory to match")
	}
	if workspace.MatchesCWD(ws, "/home/user/projectsother") {
		t.Fatal("expected prefix-only path not to match")
	}
	if !workspace.MatchesCWD(ws, "/home/user/projects") {
		t.Fatal("expected exact path to match")
	}
}

func TestPortForWorkspaceUnknown(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"alpha": {},
			"beta":  {},
		},
	}

	got := workspace.PortForWorkspace(cfg, "unknown-workspace")
	if got != -1 {
		t.Fatalf("expected -1 for unknown workspace, got %d", got)
	}
}

func TestResolveNilConfig(t *testing.T) {
	t.Parallel()

	_, err := workspace.Resolve(nil, "somename")
	if err == nil {
		t.Fatal("expected error for nil config")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestMatchesCWDNilWorkspace(t *testing.T) {
	t.Parallel()

	got := workspace.MatchesCWD(nil, "/some/path")
	if got {
		t.Fatal("expected false for nil workspace")
	}
}

func TestDockerfileSet(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Dockerfile: "https://example.com/Dockerfile",
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if resolved.Dockerfile != "https://example.com/Dockerfile" {
		t.Fatalf("dockerfile mismatch: got %q", resolved.Dockerfile)
	}
}

func TestDockerfileEmpty(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Dockerfile: "",
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}
	if resolved.Dockerfile != "" {
		t.Fatalf("expected empty dockerfile, got %q", resolved.Dockerfile)
	}
}

func TestResolveEnvGlobalOnly(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Defaults: config.Defaults{
			Env: []string{"GLOBAL_A=1", "GLOBAL_B=2"},
		},
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/tmp"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	if len(resolved.Env) != 2 {
		t.Fatalf("env length mismatch: got %#v", resolved.Env)
	}
	if resolved.Env[0] != "GLOBAL_A=1" || resolved.Env[1] != "GLOBAL_B=2" {
		t.Fatalf("env mismatch: got %#v", resolved.Env)
	}
}

func TestResolveEnvWorkspaceOnly(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/tmp"},
				Env:   []string{"WS_A=1", "WS_B=2"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	if len(resolved.Env) != 2 {
		t.Fatalf("env length mismatch: got %#v", resolved.Env)
	}
	if resolved.Env[0] != "WS_A=1" || resolved.Env[1] != "WS_B=2" {
		t.Fatalf("env mismatch: got %#v", resolved.Env)
	}
}

func TestResolveEnvMergeOverride(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Defaults: config.Defaults{
			Env: []string{"SHARED=global", "GLOBAL_ONLY=1"},
		},
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/tmp"},
				Env:   []string{"SHARED=workspace", "WS_ONLY=1"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	want := []string{"SHARED=workspace", "GLOBAL_ONLY=1", "WS_ONLY=1"}
	if len(resolved.Env) != len(want) {
		t.Fatalf("env length mismatch: got %#v want %#v", resolved.Env, want)
	}
	for i := range want {
		if resolved.Env[i] != want[i] {
			t.Fatalf("env mismatch at %d: got %#v want %#v", i, resolved.Env, want)
		}
	}
}

func TestResolveEnvFile(t *testing.T) {
	t.Parallel()

	envFile, err := os.CreateTemp("", "jailoc-default-*.env")
	if err != nil {
		t.Fatalf("CreateTemp failed: %v", err)
	}
	envFilePath := envFile.Name()
	t.Cleanup(func() { _ = os.Remove(envFilePath) })

	if err := os.WriteFile(envFilePath, []byte("FROM_FILE=ok\nOTHER=two\n"), 0o600); err != nil { //nolint:gosec // test temp file
		t.Fatalf("WriteFile failed: %v", err)
	}

	cfg := &config.Config{
		Defaults: config.Defaults{
			EnvFile: []string{envFilePath},
		},
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/tmp"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	want := []string{"FROM_FILE=ok", "OTHER=two"}
	if len(resolved.Env) != len(want) {
		t.Fatalf("env length mismatch: got %#v want %#v", resolved.Env, want)
	}
	for i := range want {
		if resolved.Env[i] != want[i] {
			t.Fatalf("env mismatch at %d: got %#v want %#v", i, resolved.Env, want)
		}
	}
}

func TestResolveEnvFullPipeline(t *testing.T) {
	t.Parallel()

	globalFile, err := os.CreateTemp("", "jailoc-global-*.env")
	if err != nil {
		t.Fatalf("CreateTemp global env failed: %v", err)
	}
	globalFilePath := globalFile.Name()
	t.Cleanup(func() { _ = os.Remove(globalFilePath) })

	workspaceFile, err := os.CreateTemp("", "jailoc-workspace-*.env")
	if err != nil {
		t.Fatalf("CreateTemp workspace env failed: %v", err)
	}
	workspaceFilePath := workspaceFile.Name()
	t.Cleanup(func() { _ = os.Remove(workspaceFilePath) })

	if err := os.WriteFile(globalFilePath, []byte("B=global-file\nC=global-file\n"), 0o600); err != nil { //nolint:gosec // test temp file
		t.Fatalf("WriteFile global env failed: %v", err)
	}
	if err := os.WriteFile(workspaceFilePath, []byte("C=workspace-file\nD=workspace-file\n"), 0o600); err != nil { //nolint:gosec // test temp file
		t.Fatalf("WriteFile workspace env failed: %v", err)
	}

	cfg := &config.Config{
		Defaults: config.Defaults{
			Env:     []string{"A=global", "B=global-inline"},
			EnvFile: []string{globalFilePath},
		},
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths:   []string{"/tmp"},
				EnvFile: []string{workspaceFilePath},
				Env:     []string{"D=workspace-inline", "A=workspace-inline"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	want := []string{"A=workspace-inline", "B=global-file", "C=workspace-file", "D=workspace-inline"}
	if len(resolved.Env) != len(want) {
		t.Fatalf("env length mismatch: got %#v want %#v", resolved.Env, want)
	}
	for i := range want {
		if resolved.Env[i] != want[i] {
			t.Fatalf("env mismatch at %d: got %#v want %#v", i, resolved.Env, want)
		}
	}
}

func TestResolveEnvFileError(t *testing.T) {
	t.Parallel()

	missingPath := filepath.Join("/tmp", "jailoc-missing-env-file-do-not-create.env")

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths:   []string{"/tmp"},
				EnvFile: []string{missingPath},
			},
		},
	}

	_, err := workspace.Resolve(cfg, "default")
	if err == nil {
		t.Fatal("expected error for missing env_file")
	}
	if !strings.Contains(err.Error(), "resolving env for workspace default") {
		t.Fatalf("unexpected error context: %v", err)
	}
	if !strings.Contains(err.Error(), missingPath) {
		t.Fatalf("expected missing path in error, got: %v", err)
	}
}

func TestResolveEnvFileDedupPaths(t *testing.T) {
	t.Parallel()

	envFile, err := os.CreateTemp("", "jailoc-shared-*.env")
	if err != nil {
		t.Fatalf("CreateTemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(envFile.Name()) }) //nolint:gosec // cleaning up temp file created in this test

	if err := os.WriteFile(envFile.Name(), []byte("SHARED=value\n"), 0o600); err != nil { //nolint:gosec // writing to temp file created in this test
		t.Fatalf("WriteFile failed: %v", err)
	}

	cfg := &config.Config{
		Defaults: config.Defaults{
			EnvFile: []string{envFile.Name()},
		},
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths:   []string{"/tmp"},
				EnvFile: []string{envFile.Name()},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	want := []string{"SHARED=value"}
	if len(resolved.Env) != len(want) {
		t.Fatalf("env length mismatch: got %#v want %#v", resolved.Env, want)
	}
	for i := range want {
		if resolved.Env[i] != want[i] {
			t.Fatalf("env mismatch at %d: got %#v want %#v", i, resolved.Env, want)
		}
	}
}

func TestResolveSSHGitFieldsFromDefaults(t *testing.T) {
	t.Parallel()

	boolTrue := true
	cfg := &config.Config{
		Defaults: config.Defaults{
			SSHAuthSock: true,
			GitConfig:   &boolTrue,
		},
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/tmp"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	if !resolved.SSHAuthSock {
		t.Fatal("expected SSHAuthSock = true from defaults")
	}
	if !resolved.GitConfig {
		t.Fatal("expected GitConfig = true from defaults")
	}
}

func TestResolveSSHGitFieldsDefaultsFalse(t *testing.T) {
	t.Parallel()

	boolFalse := false
	cfg := &config.Config{
		Defaults: config.Defaults{
			GitConfig: &boolFalse,
		},
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths: []string{"/tmp"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	if resolved.SSHAuthSock {
		t.Fatal("expected SSHAuthSock = false by default")
	}
	if resolved.GitConfig {
		t.Fatal("expected GitConfig = false when explicitly set false")
	}
}

func TestResolveSSHGitFieldsWorkspaceOverride(t *testing.T) {
	t.Parallel()

	boolTrue := true
	boolFalse := false

	tests := []struct {
		name         string
		defaultSSH   bool
		workspaceSSH *bool
		expectedSSH  bool
		defaultGit   *bool
		workspaceGit *bool
		expectedGit  bool
	}{
		{
			name:         "workspace overrides defaults true to false",
			defaultSSH:   true,
			workspaceSSH: &boolFalse,
			expectedSSH:  false,
			defaultGit:   &boolTrue,
			workspaceGit: &boolFalse,
			expectedGit:  false,
		},
		{
			name:         "workspace overrides defaults false to true",
			defaultSSH:   false,
			workspaceSSH: &boolTrue,
			expectedSSH:  true,
			defaultGit:   &boolFalse,
			workspaceGit: &boolTrue,
			expectedGit:  true,
		},
		{
			name:         "workspace nil inherits defaults",
			defaultSSH:   true,
			workspaceSSH: nil,
			expectedSSH:  true,
			defaultGit:   &boolFalse,
			workspaceGit: nil,
			expectedGit:  false,
		},
		{
			name:         "git_config defaults to true when both nil",
			defaultSSH:   false,
			workspaceSSH: nil,
			expectedSSH:  false,
			defaultGit:   nil,
			workspaceGit: nil,
			expectedGit:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults: config.Defaults{
					SSHAuthSock:       tt.defaultSSH,
					GPGAgent:          tt.defaultSSH,
					GitConfig:         tt.defaultGit,
					ImportAgentConfig: tt.defaultGit,
				},
				Workspaces: map[string]config.Workspace{
					"test": {
						Paths:             []string{"/tmp"},
						SSHAuthSock:       tt.workspaceSSH,
						GPGAgent:          tt.workspaceSSH,
						GitConfig:         tt.workspaceGit,
						ImportAgentConfig: tt.workspaceGit,
					},
				},
			}

			resolved, err := workspace.Resolve(cfg, "test")
			if err != nil {
				t.Fatalf("Resolve returned error: %v", err)
			}

			if resolved.SSHAuthSock != tt.expectedSSH {
				t.Fatalf("SSHAuthSock = %v, want %v", resolved.SSHAuthSock, tt.expectedSSH)
			}
			// gpg_agent resolves like ssh_auth_sock: off unless set, workspace wins.
			if resolved.GPGAgent != tt.expectedSSH {
				t.Fatalf("GPGAgent = %v, want %v", resolved.GPGAgent, tt.expectedSSH)
			}
			if resolved.GitConfig != tt.expectedGit {
				t.Fatalf("GitConfig = %v, want %v", resolved.GitConfig, tt.expectedGit)
			}
			// import_agent_config resolves like git_config: on unless set, workspace wins.
			if resolved.ImportAgentConfig != tt.expectedGit {
				t.Fatalf("ImportAgentConfig = %v, want %v", resolved.ImportAgentConfig, tt.expectedGit)
			}
		})
	}
}

func TestResolveImagePropagation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		workspaceImage    string
		defaultsImage     string
		expectedImage     string
		expectedImageDesc string
	}{
		{
			name:              "workspace_image_set",
			workspaceImage:    "ws:1",
			defaultsImage:     "default:2",
			expectedImage:     "ws:1",
			expectedImageDesc: "raw workspace value",
		},
		{
			name:              "workspace_image_empty_defaults_set",
			workspaceImage:    "",
			defaultsImage:     "default:2",
			expectedImage:     "",
			expectedImageDesc: "empty (defaults NOT applied in Resolve)",
		},
		{
			name:              "both_empty",
			workspaceImage:    "",
			defaultsImage:     "",
			expectedImage:     "",
			expectedImageDesc: "both empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults: config.Defaults{
					Image: tt.defaultsImage,
				},
				Workspaces: map[string]config.Workspace{
					"test": {
						Paths: []string{"/tmp"},
						Image: tt.workspaceImage,
					},
				},
			}

			resolved, err := workspace.Resolve(cfg, "test")
			if err != nil {
				t.Fatalf("Resolve returned error: %v", err)
			}

			if resolved.Image != tt.expectedImage {
				t.Fatalf("image mismatch (%s): got %q want %q", tt.expectedImageDesc, resolved.Image, tt.expectedImage)
			}
		})
	}
}

func TestResolveErrorMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		cfg         *config.Config
		workspace   string
		wantSubstrs []string
	}{
		{
			name:        "nil config includes workspace name",
			cfg:         nil,
			workspace:   "myws",
			wantSubstrs: []string{"myws", "not found"},
		},
		{
			name: "nonexistent workspace includes name",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"other": {Paths: []string{"/data"}},
				},
			},
			workspace:   "missing",
			wantSubstrs: []string{"missing", "not found"},
		},
		{
			name: "empty workspaces map includes name",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{},
			},
			workspace:   "default",
			wantSubstrs: []string{"default", "not found"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := workspace.Resolve(tt.cfg, tt.workspace)
			if err == nil {
				t.Fatal("expected error, got nil")
			}

			msg := err.Error()
			for _, sub := range tt.wantSubstrs {
				if !strings.Contains(msg, sub) {
					t.Errorf("error %q missing expected substring %q", msg, sub)
				}
			}
		})
	}
}

func TestResolveFromCWDErrorMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		cfg         *config.Config
		cwd         string
		wantSubstrs []string
	}{
		{
			name: "no matching workspace includes directory",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"default": {Paths: []string{"/home/user/projects"}},
				},
			},
			cwd:         "/unrelated/path",
			wantSubstrs: []string{"/unrelated/path", "no matching workspace"},
		},
		{
			name: "empty workspaces map includes directory",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{},
			},
			cwd:         "/some/path",
			wantSubstrs: []string{"/some/path", "no matching workspace"},
		},
		{
			name: "all workspaces have empty paths includes directory",
			cfg: &config.Config{
				Workspaces: map[string]config.Workspace{
					"default": {Paths: []string{}},
					"other":   {Paths: []string{}},
				},
			},
			cwd:         "/anywhere",
			wantSubstrs: []string{"/anywhere", "no matching workspace"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := workspace.ResolveFromCWD(tt.cfg, tt.cwd)
			if err == nil {
				t.Fatal("expected error, got nil")
			}

			msg := err.Error()
			for _, sub := range tt.wantSubstrs {
				if !strings.Contains(msg, sub) {
					t.Errorf("error %q missing expected substring %q", msg, sub)
				}
			}
		})
	}
}

func TestResolveCPUMemory(t *testing.T) {
	t.Parallel()

	f64 := func(v float64) *float64 { return &v }
	str := func(v string) *string { return &v }

	tests := []struct {
		name       string
		defCPU     *float64
		defMemory  *string
		wsCPU      *float64
		wsMemory   *string
		wantCPU    float64
		wantMemory string
	}{
		{"workspace overrides defaults cpu", f64(1.0), nil, f64(4.0), nil, 4.0, "4g"},
		{"workspace overrides defaults memory", nil, str("8g"), nil, str("16g"), 2.0, "16g"},
		{"defaults used for cpu when workspace unset", f64(1.0), nil, nil, nil, 1.0, "4g"},
		{"defaults used for memory when workspace unset", nil, str("8g"), nil, nil, 2.0, "8g"},
		{"fallback cpu when both unset", nil, nil, nil, nil, 2.0, "4g"},
		{"fallback memory when both unset", nil, nil, nil, nil, 2.0, "4g"},
		{"workspace cpu without defaults", nil, nil, f64(0.5), nil, 0.5, "4g"},
		{"workspace memory without defaults", nil, nil, nil, str("512m"), 2.0, "512m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults: config.Defaults{
					CPU:    tt.defCPU,
					Memory: tt.defMemory,
				},
				Workspaces: map[string]config.Workspace{
					"test": {
						Paths:  []string{"/data"},
						CPU:    tt.wsCPU,
						Memory: tt.wsMemory,
					},
				},
			}

			resolved, err := workspace.Resolve(cfg, "test")
			if err != nil {
				t.Fatalf("Resolve failed: %v", err)
			}

			if resolved.CPU != tt.wantCPU {
				t.Errorf("CPU: got %v, want %v", resolved.CPU, tt.wantCPU)
			}
			if resolved.Memory != tt.wantMemory {
				t.Errorf("Memory: got %q, want %q", resolved.Memory, tt.wantMemory)
			}
		})
	}
}

func TestResolveDockerDisk(t *testing.T) {
	t.Parallel()

	str := func(v string) *string { return &v }

	tests := []struct {
		name    string
		defDisk *string
		wsDisk  *string
		want    string
	}{
		{"fallback when both unset", nil, nil, "20g"},
		{"defaults used when workspace unset", str("40g"), nil, "40g"},
		{"workspace overrides defaults", str("40g"), str("100g"), "100g"},
		{"workspace without defaults", nil, str("50g"), "50g"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults: config.Defaults{DockerDisk: tt.defDisk},
				Workspaces: map[string]config.Workspace{
					"test": {Paths: []string{"/data"}, DockerDisk: tt.wsDisk},
				},
			}

			resolved, err := workspace.Resolve(cfg, "test")
			if err != nil {
				t.Fatalf("Resolve failed: %v", err)
			}
			if resolved.DockerDisk != tt.want {
				t.Errorf("DockerDisk: got %q, want %q", resolved.DockerDisk, tt.want)
			}
		})
	}
}

func TestResolveStateAndCacheDisk(t *testing.T) {
	t.Parallel()

	str := func(v string) *string { return &v }

	tests := []struct {
		name      string
		defState  *string
		wsState   *string
		defCache  *string
		wsCache   *string
		wantState string
		wantCache string
	}{
		{"fallback when both unset", nil, nil, nil, nil, "10g", "20g"},
		{"defaults used when workspace unset", str("30g"), nil, str("40g"), nil, "30g", "40g"},
		{"workspace overrides defaults", str("30g"), str("50g"), str("40g"), str("60g"), "50g", "60g"},
		{"workspace without defaults", nil, str("15g"), nil, str("25g"), "15g", "25g"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults: config.Defaults{StateDisk: tt.defState, CacheDisk: tt.defCache},
				Workspaces: map[string]config.Workspace{
					"test": {Paths: []string{"/data"}, StateDisk: tt.wsState, CacheDisk: tt.wsCache},
				},
			}

			resolved, err := workspace.Resolve(cfg, "test")
			if err != nil {
				t.Fatalf("Resolve failed: %v", err)
			}
			if resolved.StateDisk != tt.wantState {
				t.Errorf("StateDisk: got %q, want %q", resolved.StateDisk, tt.wantState)
			}
			if resolved.CacheDisk != tt.wantCache {
				t.Errorf("CacheDisk: got %q, want %q", resolved.CacheDisk, tt.wantCache)
			}
		})
	}
}

func TestResolveTimeZone(t *testing.T) {
	t.Parallel()

	str := func(v string) *string { return &v }

	tests := []struct {
		name   string
		defTZ  *string
		wsTZ   *string
		wantTZ string
	}{
		{"host zone when both unset", nil, nil, ""},
		{"defaults used when workspace unset", str("UTC"), nil, "UTC"},
		{"workspace overrides defaults", str("UTC"), str("Europe/Prague"), "Europe/Prague"},
		{"workspace without defaults", nil, str("Asia/Tokyo"), "Asia/Tokyo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults: config.Defaults{TimeZone: tt.defTZ},
				Workspaces: map[string]config.Workspace{
					"test": {Paths: []string{"/data"}, TimeZone: tt.wsTZ},
				},
			}

			resolved, err := workspace.Resolve(cfg, "test")
			if err != nil {
				t.Fatalf("Resolve failed: %v", err)
			}
			if resolved.TimeZone != tt.wantTZ {
				t.Errorf("TimeZone: got %q, want %q", resolved.TimeZone, tt.wantTZ)
			}
		})
	}
}

func TestResolveMountsDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {Paths: []string{"/tmp"}},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	want := []string{
		filepath.Join(home, ".agents") + ":/home/agent/.agents:ro",
	}

	if !reflect.DeepEqual(resolved.Mounts, want) {
		t.Fatalf("mounts mismatch: got %#v want %#v", resolved.Mounts, want)
	}
}

func TestResolveMountsOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := &config.Config{
		Defaults: config.Defaults{
			Mounts: []string{"~/custom-opencode:/home/agent/.config/opencode:rw"},
		},
		Workspaces: map[string]config.Workspace{
			"default": {Paths: []string{"/tmp"}},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	want := []string{
		filepath.Join(home, ".agents") + ":/home/agent/.agents:ro",
		filepath.Join(home, "custom-opencode") + ":/home/agent/.config/opencode:rw",
	}

	if !reflect.DeepEqual(resolved.Mounts, want) {
		t.Fatalf("mounts mismatch: got %#v want %#v", resolved.Mounts, want)
	}
}

func TestResolveMountsRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := &config.Config{
		Workspaces: map[string]config.Workspace{
			"default": {
				Paths:  []string{"/tmp"},
				Mounts: []string{"~/.config/opencode:/home/agent/.config/opencode:rw", ":/home/agent/.agents"},
			},
		},
	}

	resolved, err := workspace.Resolve(cfg, "default")
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	want := []string{
		filepath.Join(home, ".config", "opencode") + ":/home/agent/.config/opencode:rw",
	}

	if !reflect.DeepEqual(resolved.Mounts, want) {
		t.Fatalf("mounts mismatch: got %#v want %#v", resolved.Mounts, want)
	}
}

func TestResolveMountsMergeError(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Defaults: config.Defaults{
			Mounts: []string{"relative-host:/container:rw"},
		},
		Workspaces: map[string]config.Workspace{
			"default": {Paths: []string{"/tmp"}},
		},
	}

	_, err := workspace.Resolve(cfg, "default")
	if err == nil {
		t.Fatal("expected Resolve to fail when mount merge fails")
	}
	if !strings.Contains(err.Error(), "merge mounts for workspace default") {
		t.Fatalf("unexpected error context: %v", err)
	}
}

func TestResolveSecrets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		defaultSecrets config.Secrets
		wsSecrets      config.Secrets
		want           []workspace.ResolvedSecret
	}{
		{
			name: "no secrets resolves to nil",
			want: nil,
		},
		{
			name: "defaults only survive",
			defaultSecrets: config.Secrets{Env: map[string]config.Secret{
				"GH_TOKEN": {FromEnv: "GH_TOKEN_HOST"},
			}},
			want: []workspace.ResolvedSecret{
				{Name: "GH_TOKEN", Kind: workspace.SecretKindEnv, FromEnv: "GH_TOKEN_HOST"},
			},
		},
		{
			name: "env destination with file source survives",
			defaultSecrets: config.Secrets{Env: map[string]config.Secret{
				"FILE_KEY": {FromFile: "/etc/file-key"},
			}},
			want: []workspace.ResolvedSecret{
				{Name: "FILE_KEY", Kind: workspace.SecretKindEnv, FromFile: "/etc/file-key"},
			},
		},
		{
			name:      "workspace only survive",
			wsSecrets: config.Secrets{File: map[string]config.Secret{"key": {FromFile: "/etc/jailoc-key"}}},
			want: []workspace.ResolvedSecret{
				{Name: "key", Kind: workspace.SecretKindFile, FromFile: "/etc/jailoc-key"},
			},
		},
		{
			name: "file destination with environment source survives",
			wsSecrets: config.Secrets{File: map[string]config.Secret{
				"envkey": {FromEnv: "HOST_KEY"},
			}},
			want: []workspace.ResolvedSecret{
				{Name: "envkey", Kind: workspace.SecretKindFile, FromEnv: "HOST_KEY"},
			},
		},
		{
			name: "both layers survive and are sorted by name",
			defaultSecrets: config.Secrets{
				Env:  map[string]config.Secret{"zulu": {FromEnv: "ZULU_HOST"}},
				File: map[string]config.Secret{"bravo": {FromFile: "/etc/bravo"}},
			},
			wsSecrets: config.Secrets{
				Env:  map[string]config.Secret{"alpha": {FromEnv: "ALPHA_HOST"}},
				File: map[string]config.Secret{"charlie": {FromFile: "/etc/charlie"}},
			},
			want: []workspace.ResolvedSecret{
				{Name: "alpha", Kind: workspace.SecretKindEnv, FromEnv: "ALPHA_HOST"},
				{Name: "bravo", Kind: workspace.SecretKindFile, FromFile: "/etc/bravo"},
				{Name: "charlie", Kind: workspace.SecretKindFile, FromFile: "/etc/charlie"},
				{Name: "zulu", Kind: workspace.SecretKindEnv, FromEnv: "ZULU_HOST"},
			},
		},
		{
			name:           "workspace override replaces the whole defaults struct",
			defaultSecrets: config.Secrets{Env: map[string]config.Secret{"token": {FromEnv: "DEFAULTS_HOST_VAR"}}},
			wsSecrets:      config.Secrets{File: map[string]config.Secret{"token": {FromFile: "/etc/workspace-token"}}},
			want: []workspace.ResolvedSecret{
				{Name: "token", Kind: workspace.SecretKindFile, FromFile: "/etc/workspace-token"},
			},
		},
		{
			name: "workspace override drops only the overridden name",
			defaultSecrets: config.Secrets{Env: map[string]config.Secret{
				"kept":     {FromEnv: "KEPT_HOST"},
				"replaced": {FromEnv: "OLD_HOST"},
			}},
			wsSecrets: config.Secrets{File: map[string]config.Secret{"replaced": {FromFile: "/etc/new"}}},
			want: []workspace.ResolvedSecret{
				{Name: "kept", Kind: workspace.SecretKindEnv, FromEnv: "KEPT_HOST"},
				{Name: "replaced", Kind: workspace.SecretKindFile, FromFile: "/etc/new"},
			},
		},
		{
			name: "command source with ttl survives",
			defaultSecrets: config.Secrets{Env: map[string]config.Secret{
				"NPM_TOKEN": {FromCommand: "op read op://dev/npm/token", TTL: "1h"},
			}},
			wsSecrets: config.Secrets{File: map[string]config.Secret{
				"kube": {FromCommand: "vault read kube", TTL: "30m"},
			}},
			want: []workspace.ResolvedSecret{
				{Name: "NPM_TOKEN", Kind: workspace.SecretKindEnv, FromCommand: "op read op://dev/npm/token", TTL: time.Hour},
				{Name: "kube", Kind: workspace.SecretKindFile, FromCommand: "vault read kube", TTL: 30 * time.Minute},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Defaults: config.Defaults{
					Secrets: tt.defaultSecrets,
				},
				Workspaces: map[string]config.Workspace{
					"default": {
						Paths:   []string{"/tmp"},
						Secrets: tt.wsSecrets,
					},
				},
			}

			resolved, err := workspace.Resolve(cfg, "default")
			if err != nil {
				t.Fatalf("Resolve returned error: %v", err)
			}
			if !reflect.DeepEqual(resolved.Secrets, tt.want) {
				t.Fatalf("secrets mismatch: got %#v want %#v", resolved.Secrets, tt.want)
			}
		})
	}
}

func TestResolveSecretsWorkspaceOverrideAcrossKinds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		defaults config.Secrets
		override config.Secrets
		want     workspace.ResolvedSecret
	}{
		{
			name:     "env replaces env",
			defaults: config.Secrets{Env: map[string]config.Secret{"TOKEN": {FromEnv: "OLD"}}},
			override: config.Secrets{Env: map[string]config.Secret{"TOKEN": {FromEnv: "NEW"}}},
			want:     workspace.ResolvedSecret{Name: "TOKEN", Kind: workspace.SecretKindEnv, FromEnv: "NEW"},
		},
		{
			name:     "file replaces env",
			defaults: config.Secrets{Env: map[string]config.Secret{"TOKEN": {FromEnv: "OLD"}}},
			override: config.Secrets{File: map[string]config.Secret{"TOKEN": {FromFile: "/new"}}},
			want:     workspace.ResolvedSecret{Name: "TOKEN", Kind: workspace.SecretKindFile, FromFile: "/new"},
		},
		{
			name:     "env replaces file",
			defaults: config.Secrets{File: map[string]config.Secret{"TOKEN": {FromFile: "/old"}}},
			override: config.Secrets{Env: map[string]config.Secret{"TOKEN": {FromEnv: "NEW"}}},
			want:     workspace.ResolvedSecret{Name: "TOKEN", Kind: workspace.SecretKindEnv, FromEnv: "NEW"},
		},
		{
			name:     "file source replaces environment source within env destination",
			defaults: config.Secrets{Env: map[string]config.Secret{"TOKEN": {FromEnv: "OLD"}}},
			override: config.Secrets{Env: map[string]config.Secret{"TOKEN": {FromFile: "/new"}}},
			want:     workspace.ResolvedSecret{Name: "TOKEN", Kind: workspace.SecretKindEnv, FromFile: "/new"},
		},
		{
			name:     "environment source replaces file source within file destination",
			defaults: config.Secrets{File: map[string]config.Secret{"TOKEN": {FromFile: "/old"}}},
			override: config.Secrets{File: map[string]config.Secret{"TOKEN": {FromEnv: "NEW"}}},
			want:     workspace.ResolvedSecret{Name: "TOKEN", Kind: workspace.SecretKindFile, FromEnv: "NEW"},
		},
		{
			name:     "file replaces file",
			defaults: config.Secrets{File: map[string]config.Secret{"TOKEN": {FromFile: "/old"}}},
			override: config.Secrets{File: map[string]config.Secret{"TOKEN": {FromFile: "/new"}}},
			want:     workspace.ResolvedSecret{Name: "TOKEN", Kind: workspace.SecretKindFile, FromFile: "/new"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Defaults: config.Defaults{Secrets: tt.defaults},
				Workspaces: map[string]config.Workspace{
					"default": {Secrets: tt.override},
				},
			}

			resolved, err := workspace.Resolve(cfg, "default")
			if err != nil {
				t.Fatalf("Resolve returned error: %v", err)
			}
			if !reflect.DeepEqual(resolved.Secrets, []workspace.ResolvedSecret{tt.want}) {
				t.Fatalf("secrets = %#v, want %#v", resolved.Secrets, []workspace.ResolvedSecret{tt.want})
			}
		})
	}
}

func TestResolveVMBackendPortAndDocker(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		isolated     *bool
		protectGit   *bool
		docker       *bool
		wantDocker   bool
		wantIsolated bool
	}{
		{name: "docker is off by default"},
		{name: "enable_docker turns docker on", docker: new(true), wantDocker: true},
		{name: "protect_git disables docker", docker: new(true), protectGit: new(true)},
		{name: "isolated build", isolated: new(true), wantIsolated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Workspaces: map[string]config.Workspace{
				"ws": {Paths: []string{"/data/work"}, IsolatedBuild: tt.isolated, ProtectGit: tt.protectGit, EnableDocker: tt.docker},
			}}
			r, err := workspace.Resolve(cfg, "ws")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if r.EnableDocker != tt.wantDocker || r.IsolatedBuild != tt.wantIsolated {
				t.Fatalf("EnableDocker=%v IsolatedBuild=%v, want %v %v",
					r.EnableDocker, r.IsolatedBuild, tt.wantDocker, tt.wantIsolated)
			}
		})
	}
}

func TestResolveCopies(t *testing.T) {
	t.Parallel()
	defaults := config.Defaults{Snapshots: []string{"/data/npmrc:/home/agent/.npmrc:ro", "/data/gh:/home/agent/.config/gh:ro"}}
	tests := []struct {
		name      string
		snapshots []string
		want      []string
	}{
		{name: "inherits defaults", want: []string{"/data/npmrc:/home/agent/.npmrc:ro", "/data/gh:/home/agent/.config/gh:ro"}},
		{
			name:      "workspace overrides and keeps removals for built-in snapshots",
			snapshots: []string{"/data/other-npmrc:/home/agent/.npmrc:ro", ":/home/agent/.config/gh:ro", "/data/tool:/opt-tool/cfg:ro"},
			want:      []string{"/data/other-npmrc:/home/agent/.npmrc:ro", ":/home/agent/.config/gh:ro", "/data/tool:/opt-tool/cfg:ro"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Defaults: defaults, Workspaces: map[string]config.Workspace{
				"ws": {Paths: []string{"/data/work"}, Snapshots: tt.snapshots},
			}}
			r, err := workspace.Resolve(cfg, "ws")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if strings.Join(r.Snapshots, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("Snapshots = %v, want %v", r.Snapshots, tt.want)
			}
		})
	}
}

func TestResolveVMBackendMergesAllowedDestinations(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		wantHosts    []string
		wantNetworks []string
	}{
		{name: "merges defaults", wantHosts: []string{"defaults.example", "both.example", "ws.example"}, wantNetworks: []string{"10.1.0.0/16", "10.2.0.0/16"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Defaults: config.Defaults{AllowedHosts: []string{"defaults.example", "both.example"}, AllowedNetworks: []string{"10.1.0.0/16"}},
				Workspaces: map[string]config.Workspace{"ws": {
					Paths:        []string{"/data/work"},
					AllowedHosts: []string{"ws.example", "both.example"}, AllowedNetworks: []string{"10.2.0.0/16"},
				}},
			}
			r, err := workspace.Resolve(cfg, "ws")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !slices.Equal(r.AllowedHosts, tt.wantHosts) || !slices.Equal(r.AllowedNetworks, tt.wantNetworks) {
				t.Fatalf("hosts=%v networks=%v, want %v %v", r.AllowedHosts, r.AllowedNetworks, tt.wantHosts, tt.wantNetworks)
			}
		})
	}
}

func TestResolveVMPorts(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Defaults: config.Defaults{Ports: []config.Port{"3000", "8080:80"}},
		Workspaces: map[string]config.Workspace{
			"vm":    {Paths: []string{"/data/work"}, Ports: []config.Port{"8080:8000"}},
			"other": {Paths: []string{"/data/other"}},
		},
	}
	r, err := workspace.Resolve(cfg, "vm")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := []config.PortForward{{Host: 3000, Guest: 3000}, {Host: 8080, Guest: 8000}}
	if !slices.Equal(r.Ports, want) {
		t.Fatalf("Ports = %v, want %v", r.Ports, want)
	}
	d, err := workspace.Resolve(cfg, "other")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !slices.Equal(d.Ports, []config.PortForward{{Host: 3000, Guest: 3000}, {Host: 8080, Guest: 80}}) {
		t.Fatalf("inherited Ports = %v", d.Ports)
	}
}

func TestResolveAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := &config.Config{
		Defaults: config.Defaults{
			Agent: "claude",
			Agents: map[string]config.AgentSettings{
				"claude":  {Args: []string{"--model", "opus"}},
				"copilot": {Install: new(false), Args: []string{"--banner"}},
				"omo":     {Version: "5.2.0"},
				"omo-ci":  {From: "omo", Args: []string{"--print"}},
			},
		},
		Workspaces: map[string]config.Workspace{
			"inherit":  {Paths: []string{"/tmp/a"}},
			"override": {Paths: []string{"/tmp/b"}, Agent: "copilot", Agents: map[string]config.AgentSettings{"copilot": {Args: []string{}}}},
			"opencode": {Paths: []string{"/tmp/c"}, Agent: "opencode"},
			// Derived in the workspace: own args, the built-in's defaults
			// install, own version.
			"derived": {Paths: []string{"/tmp/d"}, Agent: "claude-opus", Agents: map[string]config.AgentSettings{
				"claude-opus": {From: "claude", Version: "2.1.400"},
				"claude":      {Install: new(false)},
			}},
			// Derived in the defaults: version of the built-in's table.
			"derived-defaults": {Paths: []string{"/tmp/e"}, Agent: "omo-ci"},
			"version":          {Paths: []string{"/tmp/f"}, Agent: "omo", Agents: map[string]config.AgentSettings{"omo": {Version: "5.3.0"}}},
		},
	}
	claude, _ := agent.Lookup("claude")

	tests := []struct {
		name        string
		wantAgent   string
		wantInstall bool
		wantArgs    []string
		wantVersion string
		wantMounts  []string
	}{
		{"inherit", "claude", true, []string{"--model", "opus"}, claude.Version, []string{filepath.Join(home, ".agents") + ":/home/agent/.agents:ro"}},
		{"override", "copilot", false, []string{}, "", []string{filepath.Join(home, ".agents") + ":/home/agent/.agents:ro"}},
		{"opencode", "opencode", true, nil, "", []string{filepath.Join(home, ".agents") + ":/home/agent/.agents:ro"}},
		{"derived", "claude-opus", false, []string{"--model", "opus"}, "2.1.400", []string{filepath.Join(home, ".agents") + ":/home/agent/.agents:ro"}},
		{"derived-defaults", "omo-ci", true, []string{"--print"}, "5.2.0", []string{filepath.Join(home, ".agents") + ":/home/agent/.agents:ro"}},
		{"version", "omo", true, nil, "5.3.0", []string{filepath.Join(home, ".agents") + ":/home/agent/.agents:ro"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolved, err := workspace.Resolve(cfg, tt.name)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolved.Agent.Name != tt.wantAgent || resolved.AgentInstall != tt.wantInstall || !reflect.DeepEqual(resolved.AgentArgs, tt.wantArgs) {
				t.Fatalf("agent = %q install=%v args=%#v, want %q install=%v args=%#v", resolved.Agent.Name, resolved.AgentInstall, resolved.AgentArgs, tt.wantAgent, tt.wantInstall, tt.wantArgs)
			}
			if tt.wantVersion != "" && resolved.Agent.Version != tt.wantVersion {
				t.Fatalf("version = %q, want %q", resolved.Agent.Version, tt.wantVersion)
			}
			if !reflect.DeepEqual(resolved.Mounts, tt.wantMounts) {
				t.Fatalf("mounts = %#v, want %#v", resolved.Mounts, tt.wantMounts)
			}
		})
	}

	if _, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"x": {Agent: "vim"}}}, "x"); err == nil || !strings.Contains(err.Error(), `unknown agent "vim"`) {
		t.Fatalf("Resolve unknown agent error = %v", err)
	}
}

func TestResolveAllowlists(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Defaults: config.Defaults{
			GitConfigKeys: []string{"user.*"},
			Agents: map[string]config.AgentSettings{
				"claude": {ImportConfig: []string{"~/.claude/CLAUDE.md"}},
				"opus":   {From: "claude"},
			},
		},
		Workspaces: map[string]config.Workspace{
			"inherit": {Agent: "claude"},
			"replace": {Agent: "claude", GitConfigKeys: []string{"alias.*"}, Agents: map[string]config.AgentSettings{
				"claude": {ImportConfig: []string{"~/.claude/skills", "~/.claude/agents"}},
			}},
			"none": {Agent: "claude", GitConfigKeys: []string{}, Agents: map[string]config.AgentSettings{
				"claude": {ImportConfig: []string{}},
			}},
			"derived":  {Agent: "opus"},
			"built-in": {Agent: "opencode"},
			"extra": {Agent: "claude", Agents: map[string]config.AgentSettings{
				"claude": {ImportConfigExtra: []string{"~/.claude/skills/go"}},
			}},
		},
	}
	builtinOpenCode, _ := agent.Lookup("opencode")

	tests := []struct {
		name     string
		wantKeys []string
		wantCF   []agent.ConfigFile
	}{
		{"inherit", []string{"user.*"}, []agent.ConfigFile{{Path: ".claude/CLAUDE.md"}}},
		{"replace", []string{"alias.*"}, []agent.ConfigFile{{Path: ".claude/agents"}, {Path: ".claude/skills"}}},
		{"none", []string{}, nil},
		{"derived", []string{"user.*"}, []agent.ConfigFile{{Path: ".claude/CLAUDE.md"}}},
		{"built-in", []string{"user.*"}, builtinOpenCode.ConfigFiles},
		{"extra", []string{"user.*"}, []agent.ConfigFile{{Path: ".claude/CLAUDE.md"}, {Path: ".claude/skills", Include: []string{"go"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resolved, err := workspace.Resolve(cfg, tt.name)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !reflect.DeepEqual(resolved.GitConfigKeys, tt.wantKeys) {
				t.Fatalf("GitConfigKeys = %#v, want %#v", resolved.GitConfigKeys, tt.wantKeys)
			}
			if len(resolved.Agent.ConfigFiles) != len(tt.wantCF) {
				t.Fatalf("ConfigFiles = %#v, want %#v", resolved.Agent.ConfigFiles, tt.wantCF)
			}
			for i, cf := range resolved.Agent.ConfigFiles {
				if cf.Path != tt.wantCF[i].Path || !reflect.DeepEqual(cf.Include, tt.wantCF[i].Include) {
					t.Fatalf("ConfigFiles = %#v, want %#v", resolved.Agent.ConfigFiles, tt.wantCF)
				}
			}
		})
	}

	defaults, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"x": {}}}, "x")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(defaults.GitConfigKeys, config.DefaultGitConfigKeys) {
		t.Fatalf("GitConfigKeys = %#v, want the built-in list", defaults.GitConfigKeys)
	}

	bad := &config.Config{Workspaces: map[string]config.Workspace{"x": {Agent: "claude", Agents: map[string]config.AgentSettings{
		"claude": {ImportConfig: []string{"~/.gitconfig"}},
	}}}}
	if _, err := workspace.Resolve(bad, "x"); err == nil || !strings.Contains(err.Error(), `agents.claude: import_config: "~/.gitconfig" is not part`) {
		t.Fatalf("Resolve import_config error = %v", err)
	}
}

func TestResolveAgentMountsAndProfile(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Defaults: config.Defaults{
			Mounts: []string{"/h/global:/z:rw"},
			Agents: map[string]config.AgentSettings{
				"claude": {Mounts: []string{"/h/def-claude:/x:rw", "/h/def-claude-y:/y:rw"}, Profile: new(config.NamedProfile("base"))},
				"opus":   {From: "claude", Mounts: []string{"/h/def-opus:/y:rw"}},
			},
		},
		Workspaces: map[string]config.Workspace{
			// The built-in's workspace table overrides its defaults table, the
			// custom agent's tables follow, [defaults] mounts come last.
			"derived": {Paths: []string{"/tmp/a"}, Agent: "opus", Agents: map[string]config.AgentSettings{
				"claude": {Mounts: []string{"/h/ws-claude:/x:rw", ":/home/agent/.agents"}},
				"opus":   {Mounts: []string{"/h/ws-opus:/z:ro"}},
			}},
			"builtin": {Paths: []string{"/tmp/b"}, Agent: "claude"},
			"ephemeral": {Paths: []string{"/tmp/c"}, Agent: "opus", Agents: map[string]config.AgentSettings{
				"opus": {Profile: new(config.EphemeralProfile())},
			}},
			"own-profile": {Paths: []string{"/tmp/d"}, Agent: "claude", Agents: map[string]config.AgentSettings{
				"claude": {Profile: new(config.NamedProfile("mine"))},
			}},
		},
	}

	tests := []struct {
		name        string
		wantMounts  []string
		wantProfile *config.Profile
	}{
		{"derived", []string{"/h/ws-claude:/x:rw", "/h/def-opus:/y:rw", "/h/global:/z:rw"}, nil},
		{"builtin", []string{"~/.agents:/home/agent/.agents:ro", "/h/def-claude:/x:rw", "/h/def-claude-y:/y:rw", "/h/global:/z:rw"}, new(config.NamedProfile("base"))},
		{"ephemeral", nil, new(config.EphemeralProfile())},
		{"own-profile", nil, new(config.NamedProfile("mine"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resolved, err := workspace.Resolve(cfg, tt.name)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if !reflect.DeepEqual(resolved.AgentProfile, tt.wantProfile) {
				t.Fatalf("profile = %#v, want %#v", resolved.AgentProfile, tt.wantProfile)
			}
			if tt.wantMounts == nil {
				return
			}
			want, err := config.MergeMounts(tt.wantMounts)
			if err != nil {
				t.Fatalf("MergeMounts: %v", err)
			}
			if !reflect.DeepEqual(resolved.Mounts, want) {
				t.Fatalf("mounts = %#v, want %#v", resolved.Mounts, want)
			}
		})
	}
}

func TestResolveIPv6(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Defaults: config.Defaults{Network: &config.Network{IPv6: new(true)}},
		Workspaces: map[string]config.Workspace{
			"inherited": {Paths: []string{"/data/inherited"}},
			"disabled":  {Paths: []string{"/data/disabled"}, Network: &config.Network{IPv6: new(false)}},
		},
	}
	for name, want := range map[string]bool{"inherited": true, "disabled": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resolved, err := workspace.Resolve(cfg, name)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if resolved.IPv6 != want {
				t.Fatalf("IPv6 = %v, want %v", resolved.IPv6, want)
			}
		})
	}
	resolved, err := workspace.Resolve(&config.Config{Workspaces: map[string]config.Workspace{"w": {Paths: []string{"/data/w"}}}}, "w")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.IPv6 {
		t.Fatal("IPv6 enabled by default")
	}
}

func TestResolveNetworkRulesAndLegacyMigration(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Defaults: config.Defaults{
			Agent:        "claude",
			AllowedHosts: []string{"legacy.example"},
			Network: &config.Network{
				DNS:             "9.9.9.9",
				DNSBlockedZones: []string{"bad.example."},
				AgentEndpoints:  []string{"api.anthropic.com"},
				Rules: []config.NetworkRule{
					{Name: "dev-deps", Allow: []string{"github.com", "registry.npmjs.org"}},
				},
			},
		},
		Workspaces: map[string]config.Workspace{
			"api": {
				Paths:           []string{"/data/api"},
				AllowedNetworks: []string{"10.0.0.0/8"},
				Network: &config.Network{
					Rules: []config.NetworkRule{
						{Name: "db", Allow: []string{"10.20.5.10"}, Ports: []config.RulePort{"5432"}},
					},
				},
			},
		},
	}
	r, err := workspace.Resolve(cfg, "api")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.DNSUpstream != "9.9.9.9" {
		t.Fatalf("DNSUpstream = %q, want 9.9.9.9", r.DNSUpstream)
	}
	var names []string
	for _, rule := range r.NetworkRules {
		names = append(names, rule.Name)
	}
	wantNames := []string{"dev-deps", "db", "legacy", "legacy", "legacy", "agent"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("rule names = %v, want %v", names, wantNames)
	}
	// Legacy blocked zone expands to exact and wildcard deny rule.
	if !slices.Equal(r.NetworkRules[4].Deny, []string{"bad.example", "*.bad.example"}) || r.NetworkRules[4].Proto != "any" {
		t.Fatalf("legacy blocked zone rule = %+v", r.NetworkRules[4])
	}
	// Agent rule includes Claude's endpoints on TCP/443.
	agentRule := r.NetworkRules[5]
	if agentRule.Name != "agent" || agentRule.Proto != "tcp" || !slices.Equal(agentRule.Ports, []config.RulePort{"443"}) || !slices.Contains(agentRule.Allow, "api.anthropic.com") {
		t.Fatalf("agent rule = %+v", agentRule)
	}
}

func TestResolveAgentEndpoints(t *testing.T) {
	t.Parallel()
	claude, ok := agent.Lookup("claude")
	if !ok {
		t.Fatal("claude agent not found")
	}
	tests := []struct {
		name     string
		agent    string
		defaults []string
		ws       []string
		want     []string
	}{
		{name: "unset has no agent rule", agent: "opencode"},
		{name: "defaults list", agent: "opencode", defaults: []string{"api.anthropic.com"}, want: []string{"api.anthropic.com"}},
		{name: "workspace overrides defaults", agent: "omo", defaults: []string{"api.anthropic.com"}, ws: []string{"api.openai.com", "*.example.com"}, want: []string{"api.openai.com", "*.example.com"}},
		{name: "empty workspace list drops rule", agent: "opencode", defaults: []string{"api.anthropic.com"}, ws: []string{}},
		{name: "empty defaults list drops rule", agent: "opencode1", defaults: []string{}},
		{name: "single-provider agent keeps built-in endpoints", agent: "claude", want: claude.Endpoints},
		{name: "single-provider agent ignores lists", agent: "claude", defaults: []string{}, ws: []string{"api.openai.com"}, want: claude.Endpoints},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Defaults: config.Defaults{Agent: tc.agent},
				Workspaces: map[string]config.Workspace{
					"api": {Paths: []string{"/data/api"}},
				},
			}
			if tc.defaults != nil {
				cfg.Defaults.Network = &config.Network{AgentEndpoints: tc.defaults}
			}
			if tc.ws != nil {
				ws := cfg.Workspaces["api"]
				ws.Network = &config.Network{AgentEndpoints: tc.ws}
				cfg.Workspaces["api"] = ws
			}
			r, err := workspace.Resolve(cfg, "api")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			var agentRules []config.NetworkRule
			for _, rule := range r.NetworkRules {
				if rule.Name == "agent" {
					agentRules = append(agentRules, rule)
				}
			}
			if tc.want == nil {
				if len(agentRules) != 0 {
					t.Fatalf("agent rules = %+v, want none", agentRules)
				}
				return
			}
			if len(agentRules) != 1 {
				t.Fatalf("agent rules = %+v, want one", agentRules)
			}
			if got := agentRules[0]; !slices.Equal(got.Allow, tc.want) || got.Proto != config.RuleProtoTCP || !slices.Equal(got.Ports, []config.RulePort{"443"}) {
				t.Fatalf("agent rule = %+v, want allow %v on tcp/443", got, tc.want)
			}
		})
	}
}

func TestResolveNetworkRulesHTTP(t *testing.T) {
	t.Parallel()
	plain := &config.Config{Workspaces: map[string]config.Workspace{"api": {Paths: []string{"/data/api"}}}}
	r, err := workspace.Resolve(plain, "api")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.InspectsHTTP() {
		t.Fatalf("InspectsHTTP() = true without http rules: %+v", r.NetworkRules)
	}

	cfg := &config.Config{
		Defaults: config.Defaults{Network: &config.Network{Rules: []config.NetworkRule{
			{Name: "default-http", Deny: []string{"example.com"}, HTTP: &config.HTTPMatch{Methods: []string{"DELETE"}}},
		}}},
		Workspaces: map[string]config.Workspace{"api": {
			Paths: []string{"/data/api"},
			Network: &config.Network{Rules: []config.NetworkRule{
				{Name: "gh", Allow: []string{"api.github.com"}, HTTP: &config.HTTPMatch{Methods: []string{"GET"}, Paths: []string{"/repos/**"}}},
				{Name: "empty", Allow: []string{"example.org"}, HTTP: &config.HTTPMatch{}},
			}},
		}},
	}
	r, err = workspace.Resolve(cfg, "api")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !r.InspectsHTTP() {
		t.Fatal("InspectsHTTP() = false with http rules")
	}
	byName := map[string]config.NetworkRule{}
	for _, rule := range r.NetworkRules {
		byName[rule.Name] = rule
	}
	gh := byName["gh"]
	if gh.HTTP == nil || !slices.Equal(gh.HTTP.Methods, []string{"GET"}) || !slices.Equal(gh.HTTP.Paths, []string{"/repos/**"}) {
		t.Fatalf("gh rule http = %+v", gh.HTTP)
	}
	if byName["default-http"].HTTP == nil || byName["empty"].HTTP == nil {
		t.Fatalf("http tables lost: %+v", r.NetworkRules)
	}
	if byName["agent"].HTTP != nil {
		t.Fatalf("implicit agent rule has http: %+v", byName["agent"])
	}
	// The resolved rule must not alias the loaded config.
	gh.HTTP.Methods[0] = "POST"
	if got := cfg.Workspaces["api"].Network.Rules[0].HTTP.Methods[0]; got != "GET" {
		t.Fatalf("config mutated through resolved rule: %q", got)
	}
}

func TestResolveInternalZones(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Defaults: config.Defaults{
			AllowedHosts: []string{"Legacy.Example.", "10.1.2.3", "10.2.0.0/16", "*.wild.example"},
			Network:      &config.Network{InternalZones: []string{"internal.example.com", "*.corp.example"}},
		},
		Workspaces: map[string]config.Workspace{
			"api": {
				Paths:   []string{"/data/api"},
				Network: &config.Network{InternalZones: []string{"Lab.Example.", "internal.example.com"}},
			},
		},
	}
	r, err := workspace.Resolve(cfg, "api")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := []string{"internal.example.com", "corp.example", "lab.example", "legacy.example", "wild.example"}
	if !slices.Equal(r.InternalZones, want) {
		t.Fatalf("InternalZones = %v, want %v", r.InternalZones, want)
	}
}

func TestResolveNotifications(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		defaults  string
		workspace string
		want      string
	}{
		{name: "built-in default", want: config.NotificationsAuto},
		{name: "inherits defaults", defaults: config.NotificationsOSC, want: config.NotificationsOSC},
		{name: "workspace wins", defaults: config.NotificationsOff, workspace: config.NotificationsNative, want: config.NotificationsNative},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Defaults:   config.Defaults{Notifications: tt.defaults},
				Workspaces: map[string]config.Workspace{"default": {Notifications: tt.workspace}},
			}
			resolved, err := workspace.Resolve(cfg, "default")
			if err != nil {
				t.Fatalf("Resolve() error: %v", err)
			}
			if resolved.Notifications != tt.want {
				t.Fatalf("Notifications = %q, want %q", resolved.Notifications, tt.want)
			}
		})
	}
}

func TestResolveNetworkRulesLog(t *testing.T) {
	t.Parallel()
	off, on := false, true
	plain := &config.Config{Workspaces: map[string]config.Workspace{"api": {Paths: []string{"/data/api"}}}}
	r, err := workspace.Resolve(plain, "api")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if r.HasQuietRules() {
		t.Fatalf("HasQuietRules() = true without log = false: %+v", r.NetworkRules)
	}

	cfg := &config.Config{
		Defaults: config.Defaults{Network: &config.Network{
			AgentEndpoints: []string{"api.anthropic.com"},
			Rules: []config.NetworkRule{
				{Name: "default-quiet", Allow: []string{"registry.example.com"}, Log: &off},
			},
		}},
		Workspaces: map[string]config.Workspace{"api": {
			Paths: []string{"/data/api"},
			Network: &config.Network{Rules: []config.NetworkRule{
				{Name: "ws-loud", Allow: []string{"a.example.com"}, Log: &on},
				{Name: "ws-quiet-deny", Deny: []string{"telemetry.example.com"}, HTTP: &config.HTTPMatch{}, Log: &off},
				{Name: "ws-default", Allow: []string{"b.example.com"}},
			}},
		}},
	}
	r, err = workspace.Resolve(cfg, "api")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !r.HasQuietRules() {
		t.Fatal("HasQuietRules() = false with log = false rules")
	}
	quiet := map[string]bool{}
	for _, rule := range r.NetworkRules {
		quiet[rule.Name] = rule.Quiet()
	}
	for name, want := range map[string]bool{"default-quiet": true, "ws-loud": false, "ws-quiet-deny": true, "ws-default": false, "agent": false} {
		if got, ok := quiet[name]; !ok || got != want {
			t.Errorf("rule %q quiet = %v (present %v), want %v", name, got, ok, want)
		}
	}
	// The resolved rules do not alias the loaded config.
	for i := range r.NetworkRules {
		if l := r.NetworkRules[i].Log; l != nil {
			*l = !*l
		}
	}
	if off || !on {
		t.Fatalf("resolved rules alias the loaded config: off=%v on=%v", off, on)
	}
}

func TestResolveDesktopAndProxy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		defaults     *config.Desktop
		defProxy     *config.ProxyDefaults
		ws           config.Workspace
		wantDesktop  bool
		wantProxy    []workspace.ProxyRoute
		wantNoRoutes bool
	}{
		{name: "off by default", ws: config.Workspace{}, wantNoRoutes: true},
		{name: "workspace on", ws: config.Workspace{Desktop: &config.Desktop{Enable: new(true)}}, wantDesktop: true, wantProxy: []workspace.ProxyRoute{{Name: "desktop", Port: 6080, Redirect: true}}},
		{name: "defaults on", defaults: &config.Desktop{Enable: new(true)}, ws: config.Workspace{}, wantDesktop: true, wantProxy: []workspace.ProxyRoute{{Name: "desktop", Port: 6080, Redirect: true}}},
		{name: "workspace disables defaults", defaults: &config.Desktop{Enable: new(true)}, ws: config.Workspace{Desktop: &config.Desktop{Enable: new(false)}}, wantNoRoutes: true},
		{
			name: "proxy sorted by name, auth false by default",
			ws:   config.Workspace{Proxy: config.ProxyMap(map[string]int{"zeta": 1, "app": 3000, "mid": 8080})},
			wantProxy: []workspace.ProxyRoute{
				{Name: "app", Port: 3000, Redirect: true}, {Name: "mid", Port: 8080, Redirect: true}, {Name: "zeta", Port: 1, Redirect: true},
			},
		},
		{
			name:        "desktop synthesized and sorted with proxy",
			ws:          config.Workspace{Desktop: &config.Desktop{Enable: new(true)}, Proxy: config.ProxyMap(map[string]int{"zeta": 9000, "app": 3000})},
			wantDesktop: true,
			wantProxy: []workspace.ProxyRoute{
				{Name: "app", Port: 3000, Redirect: true}, {Name: "desktop", Port: 6080, Redirect: true}, {Name: "zeta", Port: 9000, Redirect: true},
			},
		},
		{
			name:        "reserved desktop name never overridden",
			ws:          config.Workspace{Desktop: &config.Desktop{Enable: new(true)}, Proxy: config.ProxyMap(map[string]int{"desktop": 1234})},
			wantDesktop: true,
			wantProxy:   []workspace.ProxyRoute{{Name: "desktop", Port: 6080, Redirect: true}},
		},
		{
			name:        "desktop inherits default auth and redirect",
			defProxy:    &config.ProxyDefaults{Auth: new(true), Redirect: new(false)},
			ws:          config.Workspace{Desktop: &config.Desktop{Enable: new(true)}},
			wantDesktop: true,
			wantProxy:   []workspace.ProxyRoute{{Name: "desktop", Port: 6080, Auth: true}},
		},
		{
			name:     "auth inheritance and route override",
			defProxy: &config.ProxyDefaults{Auth: new(true)},
			ws: config.Workspace{
				Proxy: &config.ProxyTable{
					Routes: map[string]config.ProxyRoute{
						"app":    {Port: 3000},
						"public": {Port: 8080, Auth: new(false)},
					},
				},
			},
			wantProxy: []workspace.ProxyRoute{
				{Name: "app", Port: 3000, Auth: true, Redirect: true},
				{Name: "public", Port: 8080, Auth: false, Redirect: true},
			},
		},
		{
			name:     "redirect inherits defaults, workspace overrides defaults, route overrides workspace",
			defProxy: &config.ProxyDefaults{Redirect: new(false)},
			ws: config.Workspace{
				Proxy: &config.ProxyTable{
					Routes: map[string]config.ProxyRoute{"app": {Port: 3000}, "on": {Port: 8080, Redirect: new(true)}},
				},
			},
			wantProxy: []workspace.ProxyRoute{
				{Name: "app", Port: 3000},
				{Name: "on", Port: 8080, Redirect: true},
			},
		},
		{
			name:     "workspace redirect overrides defaults",
			defProxy: &config.ProxyDefaults{Redirect: new(true)},
			ws: config.Workspace{
				Proxy: &config.ProxyTable{
					Redirect: new(false),
					Routes:   map[string]config.ProxyRoute{"app": {Port: 3000}, "on": {Port: 8080, Redirect: new(true)}},
				},
			},
			wantProxy: []workspace.ProxyRoute{
				{Name: "app", Port: 3000},
				{Name: "on", Port: 8080, Redirect: true},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Defaults:   config.Defaults{Desktop: tt.defaults, Proxy: tt.defProxy},
				Workspaces: map[string]config.Workspace{"w": tt.ws},
			}
			got, err := workspace.Resolve(cfg, "w")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got.Desktop.Enable != tt.wantDesktop {
				t.Errorf("Desktop.Enable = %v, want %v", got.Desktop.Enable, tt.wantDesktop)
			}
			if tt.wantNoRoutes {
				if len(got.Proxy) != 0 {
					t.Errorf("Proxy = %v, want none", got.Proxy)
				}
				return
			}
			if !slices.Equal(got.Proxy, tt.wantProxy) {
				t.Errorf("Proxy = %+v, want %+v", got.Proxy, tt.wantProxy)
			}
		})
	}
}

func TestResolveDesktopChrome(t *testing.T) {
	t.Parallel()
	yes, no := new(true), new(false)
	tests := []struct {
		name     string
		defaults *config.Desktop
		ws       *config.Desktop
		want     workspace.Desktop
	}{
		{name: "off by default"},
		{name: "desktop only", ws: &config.Desktop{Enable: yes}, want: workspace.Desktop{Enable: true}},
		{name: "chrome gets the default version", ws: &config.Desktop{Enable: yes, Chrome: yes}, want: workspace.Desktop{Enable: true, Chrome: true, ChromeVersion: config.DefaultChromeVersion}},
		{name: "workspace version", ws: &config.Desktop{Enable: yes, Chrome: yes, ChromeVersion: "150.0.1.2"}, want: workspace.Desktop{Enable: true, Chrome: true, ChromeVersion: "150.0.1.2"}},
		{name: "defaults version inherited", defaults: &config.Desktop{Enable: yes, Chrome: yes, ChromeVersion: "149.0.1.2"}, want: workspace.Desktop{Enable: true, Chrome: true, ChromeVersion: "149.0.1.2"}},
		{name: "workspace version wins", defaults: &config.Desktop{Enable: yes, Chrome: yes, ChromeVersion: "149.0.1.2"}, ws: &config.Desktop{ChromeVersion: "150.0.1.2"}, want: workspace.Desktop{Enable: true, Chrome: true, ChromeVersion: "150.0.1.2"}},
		{name: "fields inherited one by one", defaults: &config.Desktop{Chrome: yes}, ws: &config.Desktop{Enable: yes}, want: workspace.Desktop{Enable: true, Chrome: true, ChromeVersion: config.DefaultChromeVersion}},
		{name: "workspace turns chrome off", defaults: &config.Desktop{Enable: yes, Chrome: yes, ChromeVersion: "149.0.1.2"}, ws: &config.Desktop{Chrome: no}, want: workspace.Desktop{Enable: true}},
		{name: "workspace turns the desktop off", defaults: &config.Desktop{Enable: yes, Chrome: yes}, ws: &config.Desktop{Enable: no}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Defaults:   config.Defaults{Desktop: tt.defaults},
				Workspaces: map[string]config.Workspace{"w": {Desktop: tt.ws}},
			}
			got, err := workspace.Resolve(cfg, "w")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got.Desktop != tt.want {
				t.Errorf("Desktop = %+v, want %+v", got.Desktop, tt.want)
			}
		})
	}
}

func TestResolveProxyPorts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		proxy config.ProxyConfig
		want  config.ProxyPorts
	}{
		{name: "zero config uses defaults", want: config.ProxyPorts{HTTP: 80, HTTPS: 443, DNS: 5399}},
		{
			name:  "configured ports",
			proxy: config.ProxyConfig{HTTPPort: new(8080), HTTPSPort: new(8443)},
			want:  config.ProxyPorts{HTTP: 8080, HTTPS: 8443, DNS: 5399},
		},
		{
			name:  "partly configured",
			proxy: config.ProxyConfig{HTTPSPort: new(8443)},
			want:  config.ProxyPorts{HTTP: 80, HTTPS: 8443, DNS: 5399},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{
				Proxy:      tt.proxy,
				Workspaces: map[string]config.Workspace{"w": {}},
			}
			got, err := workspace.Resolve(cfg, "w")
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got.ProxyPorts != tt.want {
				t.Errorf("ProxyPorts = %+v, want %+v", got.ProxyPorts, tt.want)
			}
		})
	}
}

func TestDefaultBuildContextInheritance(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir failed: %v", err)
	}

	tests := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "inherited by a workspace Dockerfile and expanded",
			toml: `
[defaults]
build_context = "~/shared-ctx"

[workspaces.default]
paths = ["/data/workspace"]
dockerfile = "https://example.com/overlay.Dockerfile"
`,
			want: filepath.Join(home, "shared-ctx"),
		},
		{
			name: "workspace build_context wins",
			toml: `
[defaults]
build_context = "~/shared-ctx"

[workspaces.default]
paths = ["/data/workspace"]
dockerfile = "https://example.com/overlay.Dockerfile"
build_context = "/data/local-ctx"
`,
			want: "/data/local-ctx",
		},
		{
			name: "ignored without a Dockerfile",
			toml: `
[defaults]
build_context = "~/shared-ctx"

[workspaces.default]
paths = ["/data/workspace"]
`,
			want: "",
		},
		{
			name: "ignored by an explicit workspace image",
			toml: `
[defaults]
build_context = "~/shared-ctx"

[workspaces.default]
paths = ["/data/workspace"]
image = "registry.example.com/ws:1"
`,
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tt.toml), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := config.LoadFrom(path)
			if err != nil {
				t.Fatalf("LoadFrom returned error: %v", err)
			}

			resolved, err := workspace.Resolve(cfg, "default")
			if err != nil {
				t.Fatalf("Resolve returned error: %v", err)
			}
			if resolved.BuildContext != tt.want {
				t.Fatalf("build context mismatch: got %q want %q", resolved.BuildContext, tt.want)
			}
		})
	}
}
