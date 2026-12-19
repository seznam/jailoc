//go:build darwin || linux

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestEffectiveBuildInputs(t *testing.T) {
	t.Parallel()
	const (
		wsDockerfile   = "/work/build/overlay.Dockerfile"
		baseDockerfile = "/trusted/base.Dockerfile"
		context        = "/trusted/context"
		url            = "https://example.com/overlay.Dockerfile"
	)
	tests := []struct {
		name          string
		defaultsImage string
		base          string
		ws            workspace.Resolved
		want          []buildInput
	}{
		{
			name: "workspace image builds nothing",
			base: baseDockerfile,
			ws:   workspace.Resolved{Image: "registry.example.com/ws:1"},
		},
		{
			name:          "default image without a Dockerfile builds nothing",
			defaultsImage: "registry.example.com/default:1",
			base:          baseDockerfile,
			ws:            workspace.Resolved{BuildContext: context},
		},
		{
			name:          "default image overlay ignores the base Dockerfile",
			defaultsImage: "registry.example.com/default:1",
			base:          baseDockerfile,
			ws:            workspace.Resolved{Dockerfile: wsDockerfile},
			want: []buildInput{
				{kind: inputDockerfile, path: wsDockerfile},
				{kind: inputContext, path: "/work/build", dir: true},
			},
		},
		{
			name: "local Dockerfile defaults the context to its directory",
			ws:   workspace.Resolved{Dockerfile: wsDockerfile},
			want: []buildInput{
				{kind: inputDockerfile, path: wsDockerfile},
				{kind: inputContext, path: "/work/build", dir: true},
			},
		},
		{
			name: "explicit context replaces the default",
			ws:   workspace.Resolved{Dockerfile: wsDockerfile, BuildContext: context},
			want: []buildInput{
				{kind: inputDockerfile, path: wsDockerfile},
				{kind: inputContext, path: context, dir: true},
			},
		},
		{
			name: "URL Dockerfile without a context reads nothing local",
			base: "https://example.com/base.Dockerfile",
			ws:   workspace.Resolved{Dockerfile: url},
		},
		{
			name: "URL Dockerfile with a context",
			ws:   workspace.Resolved{Dockerfile: url, BuildContext: context},
			want: []buildInput{{kind: inputContext, path: context, dir: true}},
		},
		{
			name: "base Dockerfile without an overlay ignores the context",
			base: baseDockerfile,
			ws:   workspace.Resolved{BuildContext: context},
			want: []buildInput{{kind: inputBaseDockerfile, path: baseDockerfile}},
		},
		{
			name: "base Dockerfile and overlay",
			base: "  " + baseDockerfile + " ",
			ws:   workspace.Resolved{Dockerfile: wsDockerfile, BuildContext: context + "/"},
			want: []buildInput{
				{kind: inputBaseDockerfile, path: baseDockerfile},
				{kind: inputDockerfile, path: wsDockerfile},
				{kind: inputContext, path: context + "/", dir: true},
			},
		},
		{
			name: "workspace paths stay as the build opens them",
			ws:   workspace.Resolved{Dockerfile: "/work/link/../overlay.Dockerfile", BuildContext: "/trusted/context/ "},
			want: []buildInput{
				{kind: inputDockerfile, path: "/work/link/../overlay.Dockerfile"},
				{kind: inputContext, path: "/trusted/context/ ", dir: true},
			},
		},
		{
			name: "default context is the lexical directory of the Dockerfile",
			ws:   workspace.Resolved{Dockerfile: "/work/link/../overlay.Dockerfile"},
			want: []buildInput{
				{kind: inputDockerfile, path: "/work/link/../overlay.Dockerfile"},
				{kind: inputContext, path: "/work", dir: true},
			},
		},
		{
			name: "blank Dockerfile builds no overlay",
			ws:   workspace.Resolved{Dockerfile: " ", BuildContext: context},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Base: config.BaseConfig{Dockerfile: tt.base}}
			cfg.Defaults.Image = tt.defaultsImage
			got, err := effectiveBuildInputs(cfg, &tt.ws)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("effectiveBuildInputs() = %+v\nwant                   %+v", got, tt.want)
			}
		})
	}
}

func TestEffectiveBuildInputsDefaultBuildContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dockerfile := filepath.Join(dir, "overlay.Dockerfile")
	defaultCtx := filepath.Join(dir, "shared-ctx")
	localCtx := filepath.Join(dir, "local-ctx")
	tests := []struct {
		name string
		ws   string
		want []buildInput
	}{
		{
			name: "default context is a build input",
			ws:   "dockerfile = \"" + dockerfile + "\"\n",
			want: []buildInput{
				{kind: inputDockerfile, path: dockerfile},
				{kind: inputContext, path: defaultCtx, dir: true},
			},
		},
		{
			name: "workspace context wins",
			ws:   "dockerfile = \"" + dockerfile + "\"\nbuild_context = \"" + localCtx + "\"\n",
			want: []buildInput{
				{kind: inputDockerfile, path: dockerfile},
				{kind: inputContext, path: localCtx, dir: true},
			},
		},
		{
			name: "no Dockerfile ignores the default context",
			ws:   "",
		},
		{
			name: "workspace image ignores the default context",
			ws:   "image = \"registry.example.com/ws:1\"\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.toml")
			content := "[defaults]\nbuild_context = \"" + defaultCtx + "\"\n\n[workspaces.default]\npaths = [\"/data/workspace\"]\n" + tt.ws
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadFrom(path)
			if err != nil {
				t.Fatal(err)
			}
			ws, err := workspace.Resolve(cfg, "default")
			if err != nil {
				t.Fatal(err)
			}
			got, err := effectiveBuildInputs(cfg, ws)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("effectiveBuildInputs() = %+v\nwant                   %+v", got, tt.want)
			}
		})
	}
}

func TestEffectiveBuildInputsInvalidSource(t *testing.T) {
	t.Parallel()
	_, err := effectiveBuildInputs(&config.Config{}, &workspace.Resolved{Dockerfile: "relative/Dockerfile"})
	if err == nil {
		t.Fatal("effectiveBuildInputs() = nil error, want an unsupported source error")
	}
	assertContains(t, err.Error(), "relative/Dockerfile")
}

// TestEffectiveBuildInputsKeepsRawPaths pins that the paths the build reads
// are reported exactly as the builder receives them: the base Dockerfile
// trimmed, the workspace Dockerfile and context raw, the implicit context
// filepath.Dir of the raw Dockerfile. Cleaning "link/.." lexically would
// name a different file than the one the build opens.
func TestEffectiveBuildInputsKeepsRawPaths(t *testing.T) {
	t.Parallel()
	const (
		base       = "/trusted/link/../base.Dockerfile"
		dockerfile = "/work/link/../build/overlay.Dockerfile"
		buildCtx   = "/trusted/link/../context"
	)
	tests := []struct {
		name string
		base string
		ws   workspace.Resolved
		want []buildInput
	}{
		{
			name: "base Dockerfile is trimmed but not cleaned",
			base: "  " + base + "\t ",
			want: []buildInput{{kind: inputBaseDockerfile, path: base}},
		},
		{
			name: "workspace Dockerfile and context stay raw including trailing whitespace",
			ws:   workspace.Resolved{Dockerfile: dockerfile + " ", BuildContext: buildCtx + " "},
			want: []buildInput{
				{kind: inputDockerfile, path: dockerfile + " "},
				{kind: inputContext, path: buildCtx + " ", dir: true},
			},
		},
		{
			name: "workspace Dockerfile with link and parent stays raw",
			ws:   workspace.Resolved{Dockerfile: dockerfile, BuildContext: buildCtx},
			want: []buildInput{
				{kind: inputDockerfile, path: dockerfile},
				{kind: inputContext, path: buildCtx, dir: true},
			},
		},
		{
			name: "implicit context is the directory of the raw Dockerfile",
			ws:   workspace.Resolved{Dockerfile: dockerfile},
			want: []buildInput{
				{kind: inputDockerfile, path: dockerfile},
				{kind: inputContext, path: "/work/build", dir: true},
			},
		},
		{
			// The builder takes filepath.Dir of the raw value, whose last
			// element here is the file " ". Trimming first would read "/work".
			name: "implicit context of a Dockerfile named by whitespace",
			ws:   workspace.Resolved{Dockerfile: "/work/build/ "},
			want: []buildInput{
				{kind: inputDockerfile, path: "/work/build/ "},
				{kind: inputContext, path: "/work/build", dir: true},
			},
		},
		{
			name: "blank base and blank context change nothing",
			base: " \t ",
			ws:   workspace.Resolved{Dockerfile: dockerfile, BuildContext: "\t  "},
			want: []buildInput{
				{kind: inputDockerfile, path: dockerfile},
				{kind: inputContext, path: "/work/build", dir: true},
			},
		},
		{
			name: "blank Dockerfile builds no overlay and ignores the context",
			base: " ",
			ws:   workspace.Resolved{Dockerfile: " \t", BuildContext: buildCtx},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Base: config.BaseConfig{Dockerfile: tt.base}}
			got, err := effectiveBuildInputs(cfg, &tt.ws)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("effectiveBuildInputs() = %+v\nwant                   %+v", got, tt.want)
			}
		})
	}
}

func TestCheckBuildInputs(t *testing.T) {
	t.Parallel()
	// The errors name the real paths of detours, and t.TempDir is under a
	// symbolic link on macOS.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	trusted := filepath.Join(dir, "trusted")
	for _, d := range []string{filepath.Join(work, "build"), filepath.Join(trusted, "ctx"), filepath.Join(dir, "hard"), filepath.Join(dir, "linked", "sub")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{filepath.Join(work, "build", "Dockerfile"), filepath.Join(trusted, "Dockerfile"), filepath.Join(dir, "hard", "Dockerfile")} {
		if err := os.WriteFile(f, []byte("FROM scratch\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	links := [][2]string{
		{trusted, filepath.Join(dir, "trusted-alias")},
		{work, filepath.Join(dir, "work-alias")},
		// A link the workspace can repoint, reached from outside the share.
		{trusted, filepath.Join(work, "escape")},
		{filepath.Join(work, "escape"), filepath.Join(dir, "via")},
		// Outside every share, ".." after it goes up from its target.
		{filepath.Join(work, "build"), filepath.Join(trusted, "up")},
		// Dangling until the guest creates the target.
		{filepath.Join(work, "later", "Dockerfile"), filepath.Join(trusted, "later.Dockerfile")},
	}
	for _, l := range links {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(dir, "hard", "Dockerfile"), filepath.Join(work, "hardcopy")); err != nil {
		t.Fatal(err)
	}
	// A context file whose other name lies in a read-write share.
	if err := os.WriteFile(filepath.Join(dir, "linked", "sub", "script.sh"), []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "linked", "sub", "script.sh"), filepath.Join(work, "script.sh")); err != nil {
		t.Fatal(err)
	}
	rw := func(host string) workspaceShare {
		return workspaceShare{workspace: "app", share: vm.Share{HostPath: host, GuestPath: host}}
	}
	file := func(p string) buildInput { return buildInput{kind: inputDockerfile, path: p} }
	ctx := func(p string) buildInput { return buildInput{kind: inputContext, path: p, dir: true} }

	tests := []struct {
		name    string
		inputs  []buildInput
		exports []workspaceShare
		wantErr string
	}{
		{"context equals a read-write share", []buildInput{ctx(work)}, []workspaceShare{rw(work)}, "lies in the read-write share"},
		{"Dockerfile inside a read-write share", []buildInput{file(filepath.Join(work, "build", "Dockerfile"))}, []workspaceShare{rw(work)}, "lies in the read-write share"},
		{"context contains a read-write share", []buildInput{ctx(dir)}, []workspaceShare{rw(work)}, "contains the read-write share"},
		{"Dockerfile beside a read-write share", []buildInput{file(filepath.Join(trusted, "Dockerfile"))}, []workspaceShare{rw(filepath.Join(trusted, "ctx"))}, ""},
		{"read-only share of the inputs", []buildInput{ctx(work), file(filepath.Join(work, "build", "Dockerfile"))}, []workspaceShare{{workspace: "app", share: vm.Share{HostPath: work, ReadOnly: true}}}, ""},
		{"inputs outside read-write shares", []buildInput{file(filepath.Join(trusted, "Dockerfile")), ctx(filepath.Join(trusted, "ctx"))}, []workspaceShare{rw(filepath.Join(work, "build"))}, ""},
		{"share reaches the context through an alias", []buildInput{ctx(filepath.Join(trusted, "ctx"))}, []workspaceShare{rw(filepath.Join(dir, "trusted-alias"))}, "lies in the read-write share"},
		{"input reaches a share through an alias", []buildInput{ctx(filepath.Join(dir, "work-alias", "build"))}, []workspaceShare{rw(work)}, "lies in the read-write share"},
		{"input runs through a link inside a read-write share", []buildInput{file(filepath.Join(dir, "via", "Dockerfile"))}, []workspaceShare{rw(work)}, "symbolic link"},
		{"share of another workspace", []buildInput{file(filepath.Join(work, "build", "Dockerfile"))}, []workspaceShare{{workspace: "other", share: vm.Share{HostPath: work}}}, `workspace "other"`},
		{"missing context inside a read-write share", []buildInput{ctx(filepath.Join(work, "missing", "ctx"))}, []workspaceShare{rw(work)}, "lies in the read-write share"},
		{"hard-linked Dockerfile", []buildInput{file(filepath.Join(dir, "hard", "Dockerfile"))}, []workspaceShare{rw(work)}, "hard link"},
		{"hard-linked Dockerfile without read-write shares", []buildInput{file(filepath.Join(dir, "hard", "Dockerfile"))}, []workspaceShare{{workspace: "app", share: vm.Share{HostPath: work, ReadOnly: true}}}, ""},
		{"hard-linked file in a build context", []buildInput{ctx(filepath.Join(dir, "linked"))}, []workspaceShare{rw(work)}, "has other hard links"},
		{"hard-linked file in a build context without read-write shares", []buildInput{ctx(filepath.Join(dir, "linked"))}, []workspaceShare{{workspace: "app", share: vm.Share{HostPath: work, ReadOnly: true}}}, ""},
		{"missing read-write share beside the inputs", []buildInput{file(filepath.Join(trusted, "Dockerfile"))}, []workspaceShare{rw(filepath.Join(dir, "gone"))}, ""},
		{"missing read-write share inside a build context", []buildInput{ctx(trusted)}, []workspaceShare{rw(filepath.Join(trusted, "gone"))}, "contains the read-write share"},
		{"unresolvable read-write share", []buildInput{file(filepath.Join(trusted, "Dockerfile"))}, []workspaceShare{rw(filepath.Join(trusted, "Dockerfile", "sub"))}, "resolve the read-write share"},
		{"dot-dot after a link leads into a read-write share", []buildInput{file(trusted + "/up/../Dockerfile")}, []workspaceShare{rw(work)}, "Dockerfile " + trusted + "/up/../Dockerfile" + ` of workspace "app" lies in the read-write share`},
		{"dangling link into a read-write share", []buildInput{file(filepath.Join(trusted, "later.Dockerfile"))}, []workspaceShare{rw(work)}, "lies in the read-write share"},
		{"dot-dot after a missing component", []buildInput{file(trusted + "/nothing/../Dockerfile")}, []workspaceShare{rw(work)}, "does not exist and the path goes up from it"},
		{"dot-dot detours through a directory inside a read-write share", []buildInput{file(work + "/build/../../trusted/Dockerfile")}, []workspaceShare{rw(work)}, "runs through " + `"` + filepath.Join(work, "build") + `" inside the read-write share`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkBuildInputs("app", tt.inputs, tt.exports)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkBuildInputs() = nil, want %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCheckBuildInputsReportsEveryConflict(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	dockerfile := filepath.Join(work, "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inputs := []buildInput{{kind: inputDockerfile, path: dockerfile}, {kind: inputContext, path: work, dir: true}}
	exports := []workspaceShare{{workspace: "app", share: vm.Share{HostPath: work}}, {workspace: "other", share: vm.Share{HostPath: work}}}
	err := checkBuildInputs("app", inputs, exports)
	if err == nil {
		t.Fatal("checkBuildInputs() = nil, want conflicts")
	}
	for _, want := range []string{
		"Dockerfile " + dockerfile + ` of workspace "app" lies in the read-write share ` + work + ` of workspace "app"`,
		"build context " + work + ` of workspace "app" lies in the read-write share ` + work + ` of workspace "other"`,
	} {
		assertContains(t, err.Error(), want)
	}
}

// TestBuildInputsOfLinkedPaths drives raw build input paths that contain
// symbolic links, "..", or dangling targets through effectiveBuildInputs and
// checkBuildInputs, and through checkBuildInputs alone. Every raw path is
// built by concatenation so that nothing cleans it before the build opens it.
func TestBuildInputsOfLinkedPaths(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var (
		share     = dir + "/share"
		trusted   = dir + "/trusted"
		elsewhere = dir + "/elsewhere"
	)
	for _, d := range []string{share + "/sub", trusted + "/ctx", elsewhere} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		share + "/Dockerfile":        "FROM share\n",
		share + "/base.Dockerfile":   "FROM share-base\n",
		share + "/marker":            "share\n",
		trusted + "/Dockerfile":      "FROM trusted\n",
		trusted + "/base.Dockerfile": "FROM trusted-base\n",
		trusted + "/marker":          "trusted\n",
	}
	for f, content := range files {
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		// A trusted link into an existing subdirectory of the share: "link/.."
		// is the share itself, not trusted.
		trusted + "/link": share + "/sub",
		// Dangling links whose targets the guest can create in the share.
		trusted + "/dangling-abs":     share + "/missing/Dockerfile",
		trusted + "/dangling-rel":     "../share/missing/Dockerfile",
		trusted + "/dangling-ctx-abs": share + "/missing-ctx",
		trusted + "/dangling-ctx-rel": "../share/missing-ctx",
		trusted + "/deep":             "../share/a/b/c/Dockerfile",
		// A dangling link to a missing target outside every share.
		trusted + "/out-missing": "../elsewhere/x/y/Dockerfile",
		// Trusted links whose targets contain "..", behind another link.
		trusted + "/dots-existing": "link/../Dockerfile",
		trusted + "/dots-missing":  "link/../missing/Dockerfile",
		// A link the guest can repoint, followed by "..": "wl/.." is trusted.
		share + "/wl": trusted + "/ctx",
	}
	for l, target := range links {
		if err := os.Symlink(target, l); err != nil {
			t.Fatal(err)
		}
	}
	rw := workspaceShare{workspace: "app", share: vm.Share{HostPath: share}}
	ro := workspaceShare{workspace: "app", share: vm.Share{HostPath: share, ReadOnly: true}}
	plainFile := buildInput{kind: inputDockerfile, path: trusted + "/Dockerfile"}
	plainCtx := buildInput{kind: inputContext, path: trusted + "/ctx", dir: true}
	file := func(p string) []buildInput { return []buildInput{{kind: inputDockerfile, path: p}, plainCtx} }
	ctx := func(p string) []buildInput { return []buildInput{plainFile, {kind: inputContext, path: p, dir: true}} }
	base := func(p string) []buildInput { return []buildInput{{kind: inputBaseDockerfile, path: p}} }

	tests := []struct {
		name    string
		inputs  []buildInput
		exports []workspaceShare
		wantErr string
		// read is a path the build opens and the content it must have, to
		// show the raw path names the file the test claims it does.
		read, content string
	}{
		{"Dockerfile through a link into the share and ..", file(trusted + "/link/../Dockerfile"), []workspaceShare{rw}, "lies in the read-write share", trusted + "/link/../Dockerfile", "FROM share\n"},
		{"context through a link into the share and ..", ctx(trusted + "/link/.."), []workspaceShare{rw}, "read-write share", trusted + "/link/../marker", "share\n"},
		{"base Dockerfile through a link into the share and ..", base(trusted + "/link/../base.Dockerfile"), []workspaceShare{rw}, "lies in the read-write share", trusted + "/link/../base.Dockerfile", "FROM share-base\n"},
		{"dangling absolute link Dockerfile", file(trusted + "/dangling-abs"), []workspaceShare{rw}, "read-write share", "", ""},
		{"dangling relative link Dockerfile", file(trusted + "/dangling-rel"), []workspaceShare{rw}, "read-write share", "", ""},
		{"dangling absolute link context", ctx(trusted + "/dangling-ctx-abs"), []workspaceShare{rw}, "read-write share", "", ""},
		{"dangling relative link context", ctx(trusted + "/dangling-ctx-rel"), []workspaceShare{rw}, "read-write share", "", ""},
		{"dangling base Dockerfile link", base(trusted + "/dangling-rel"), []workspaceShare{rw}, "read-write share", "", ""},
		{"link to a missing multi-component target", file(trusted + "/deep"), []workspaceShare{rw}, "read-write share", "", ""},
		{"link target with .. behind a link, existing", file(trusted + "/dots-existing"), []workspaceShare{rw}, "lies in the read-write share", trusted + "/dots-existing", "FROM share\n"},
		{"link target with .. behind a link, missing", file(trusted + "/dots-missing"), []workspaceShare{rw}, "read-write share", "", ""},
		{"Dockerfile through a writable link and ..", file(share + "/wl/../Dockerfile"), []workspaceShare{rw}, "symbolic link", share + "/wl/../Dockerfile", "FROM trusted\n"},
		{"context through a writable link and ..", ctx(share + "/wl/.."), []workspaceShare{rw}, "symbolic link", share + "/wl/../marker", "trusted\n"},
		{"missing target outside the shares", file(trusted + "/out-missing"), []workspaceShare{rw}, "", "", ""},
		{"dangling link into a read-only share", file(trusted + "/dangling-abs"), []workspaceShare{ro}, "", "", ""},
		{"link and .. into a read-only share", file(trusted + "/link/../Dockerfile"), []workspaceShare{ro}, "", trusted + "/link/../Dockerfile", "FROM share\n"},
		{"writable link and .. in a read-only share", ctx(share + "/wl/.."), []workspaceShare{ro}, "", "", ""},
		{"dangling link without shares", file(trusted + "/dangling-abs"), nil, "", "", ""},
		{"link and .. without shares", file(trusted + "/link/../Dockerfile"), nil, "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.read != "" {
				got, err := os.ReadFile(tt.read)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != tt.content {
					t.Fatalf("%s holds %q, want %q", tt.read, got, tt.content)
				}
			}
			assertErr := func(t *testing.T, err error) {
				t.Helper()
				if tt.wantErr == "" {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil {
					t.Fatalf("check = nil, want %q", tt.wantErr)
				}
				assertContains(t, err.Error(), tt.wantErr)
			}
			t.Run("raw inputs", func(t *testing.T) {
				assertErr(t, checkBuildInputs("app", tt.inputs, tt.exports))
			})
			t.Run("from the configuration", func(t *testing.T) {
				cfg, ws := buildInputsConfig(tt.inputs)
				inputs, err := effectiveBuildInputs(cfg, ws)
				if err != nil {
					t.Fatal(err)
				}
				assertErr(t, checkBuildInputs("app", inputs, tt.exports))
			})
		})
	}
}

// buildInputsConfig returns the configuration and workspace whose build
// reads exactly the raw inputs: the base Dockerfile padded with whitespace as
// a user may write it, the workspace Dockerfile and context as they are.
func buildInputsConfig(inputs []buildInput) (*config.Config, *workspace.Resolved) {
	cfg, ws := &config.Config{}, &workspace.Resolved{}
	for _, in := range inputs {
		switch in.kind {
		case inputBaseDockerfile:
			cfg.Base.Dockerfile = "  " + in.path + "  "
		case inputDockerfile:
			ws.Dockerfile = in.path
		case inputContext:
			ws.BuildContext = in.path
		}
	}
	return cfg, ws
}

// writeBuildInputTree creates dirs, then files with their content.
func writeBuildInputTree(t *testing.T, dirs []string, files map[string]string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for f, content := range files {
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCheckBuildInputsReplaceableDirectory pins that an input may not run
// through an ordinary directory of a read-write share: share/sub/../../trusted
// opens the trusted tree until the guest replaces share/sub with the link
// "evil/a/b", then share/evil/trusted. Each case owns its fixture.
func TestCheckBuildInputsReplaceableDirectory(t *testing.T) {
	t.Parallel()
	const (
		through  = "/sub/../../trusted"
		atRoot   = "/../trusted"
		rwErrMsg = "read-write share"
	)
	tests := []struct {
		name string
		kind string
		via  string
		mode string // "rw", "ro" or "none"
		// attack replaces share/sub with a link after the check.
		attack  bool
		wantErr string
	}{
		{"Dockerfile through a replaceable directory", inputDockerfile, through, "rw", true, rwErrMsg},
		{"base Dockerfile through a replaceable directory", inputBaseDockerfile, through, "rw", true, rwErrMsg},
		{"build context through a replaceable directory", inputContext, through, "rw", true, rwErrMsg},
		{"Dockerfile through a replaceable directory in a read-only share", inputDockerfile, through, "ro", false, ""},
		{"base Dockerfile through a replaceable directory in a read-only share", inputBaseDockerfile, through, "ro", false, ""},
		{"build context through a replaceable directory in a read-only share", inputContext, through, "ro", false, ""},
		{"Dockerfile through a replaceable directory without shares", inputDockerfile, through, "none", false, ""},
		{"build context through a replaceable directory without shares", inputContext, through, "none", false, ""},
		// Stepping out of the share root itself names no directory the guest can replace.
		{"Dockerfile stepping out of the share root", inputDockerfile, atRoot, "rw", false, ""},
		{"base Dockerfile stepping out of the share root", inputBaseDockerfile, atRoot, "rw", false, ""},
		{"build context stepping out of the share root", inputContext, atRoot, "rw", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			share, trusted, evil := dir+"/share", dir+"/trusted", dir+"/share/evil/trusted"
			file := map[string]string{
				inputDockerfile:     "Dockerfile",
				inputBaseDockerfile: "base.Dockerfile",
				inputContext:        "marker",
			}[tt.kind]
			files := map[string]string{}
			for _, d := range []string{trusted, evil} {
				for _, f := range []string{"Dockerfile", "base.Dockerfile", "marker"} {
					files[d+"/"+f] = d + "/" + f + "\n"
				}
			}
			writeBuildInputTree(t, []string{share + "/sub", share + "/evil/a/b", trusted + "/ctx", evil}, files)

			raw := share + tt.via
			if tt.kind != inputContext {
				raw += "/" + file
			}
			in := buildInput{kind: tt.kind, path: raw, dir: tt.kind == inputContext}
			inputs := []buildInput{in}
			switch tt.kind {
			case inputDockerfile:
				inputs = append(inputs, buildInput{kind: inputContext, path: trusted + "/ctx", dir: true})
			case inputContext:
				inputs = append(inputs, buildInput{kind: inputDockerfile, path: trusted + "/Dockerfile"})
			}
			var exports []workspaceShare
			switch tt.mode {
			case "rw":
				exports = []workspaceShare{{workspace: "app", share: vm.Share{HostPath: share}}}
			case "ro":
				exports = []workspaceShare{{workspace: "app", share: vm.Share{HostPath: share, ReadOnly: true}}}
			}

			readPath := share + tt.via + "/" + file
			wantContent := trusted + "/" + file + "\n"
			got, err := os.ReadFile(readPath) //nolint:gosec // G304: path of a fixture this test owns; it must stay uncleaned
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != wantContent {
				t.Fatalf("before the replacement %s holds %q, want %q", readPath, got, wantContent)
			}

			err = checkBuildInputs("app", inputs, exports)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("checkBuildInputs() = %v, want nil", err)
			case tt.wantErr != "" && err == nil:
				t.Errorf("checkBuildInputs() = nil before the replacement, want %q", tt.wantErr)
			case tt.wantErr != "":
				assertContains(t, err.Error(), tt.wantErr)
			}
			if !tt.attack {
				return
			}

			if err := os.Remove(share + "/sub"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("evil/a/b", share+"/sub"); err != nil {
				t.Fatal(err)
			}
			got, err = os.ReadFile(readPath) //nolint:gosec // G304: path of a fixture this test owns; it must stay uncleaned
			if err != nil {
				t.Fatal(err)
			}
			if want := evil + "/" + file + "\n"; string(got) != want {
				t.Fatalf("after the replacement %s holds %q, want %q", readPath, got, want)
			}
		})
	}
}

func TestContextHardLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, f := range []string{"a", "b/c", "b/d/e"} {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := contextHardLink(dir, 100, hardLinked); err != nil || got != "" {
		t.Fatalf("contextHardLink() = %q, %v; want no hard link", got, err)
	}
	if _, err := contextHardLink(dir, 3, hardLinked); err == nil {
		t.Fatal("contextHardLink() over the limit = nil error, want too many entries")
	} else {
		assertContains(t, err.Error(), "more than 3 entries")
	}
	if err := os.Link(filepath.Join(dir, "b", "d", "e"), filepath.Join(t.TempDir(), "other")); err != nil {
		t.Fatal(err)
	}
	if got, err := contextHardLink(dir, 100, func(fs.FileInfo) bool { return false }); err != nil || got != "" {
		t.Fatalf("contextHardLink() with links nothing exposes = %q, %v; want none", got, err)
	}
	if got, err := contextHardLink(dir, 100, hardLinked); err != nil || got != filepath.Join(dir, "b", "d", "e") {
		t.Fatalf("contextHardLink() = %q, %v; want %q", got, err, filepath.Join(dir, "b", "d", "e"))
	}
}

// fakeWorkspaceVM records a workspace VM with shares under root whose
// supervisor has pid.
func fakeWorkspaceVM(t *testing.T, root, name string, pid int, shares ...vm.Share) {
	t.Helper()
	fakeWorkspaceSpec(t, root, name, pid, vm.Spec{Shares: shares})
}

// fakeWorkspaceSpec records the workspace VM of spec under root whose
// supervisor has pid. A supervisor that is alive means a VM that ran through
// admitVM, so it has the admission record of its start; a stopped VM has none,
// which tests of the refused start rely on.
func fakeWorkspaceSpec(t *testing.T, root, name string, pid int, spec vm.Spec) {
	t.Helper()
	stateDir := filepath.Join(root, "workspaces", name)
	spec.Kind, spec.Workspace, spec.StateDir = vm.KindWorkspace, name, stateDir
	if err := vm.WriteSpec(spec); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(vm.State{PID: pid, Ready: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(stateDir), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if pid != 0 {
		if err := writeAdmission(stateDir, spec.Shares, vm.RunnerWritableFiles(spec), nil); err != nil {
			t.Fatal(err)
		}
	}
}

// fakeStartingWorkspace records a start of workspace name under root that
// holds its start lock until the test ends. Its admission record reserves the
// runner files writableFiles.
func fakeStartingWorkspace(t *testing.T, root, name string, shares []vm.Share, writableFiles []string, inputs []buildInput) {
	t.Helper()
	stateDir := filepath.Join(root, "workspaces", name)
	lock, err := holdStartLock(stateDir, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := writeAdmission(stateDir, shares, writableFiles, inputs); err != nil {
		t.Fatal(err)
	}
}

func TestTracePath(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a/b", "c"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range [][2]string{{filepath.Join(dir, "a", "b"), filepath.Join(dir, "c", "ab")}, {"../missing/x", filepath.Join(dir, "c", "dangling")}} {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		path        string
		wantReal    string
		wantLinks   []string
		wantDetours []string
	}{
		{filepath.Join(dir, "a", "b"), filepath.Join(dir, "a", "b"), nil, nil},
		{dir + "/c/ab/../f", filepath.Join(dir, "a", "f"), []string{filepath.Join(dir, "c", "ab")}, []string{filepath.Join(dir, "c"), filepath.Join(dir, "a", "b")}},
		{filepath.Join(dir, "c", "dangling"), filepath.Join(dir, "missing", "x"), []string{filepath.Join(dir, "c", "dangling")}, []string{filepath.Join(dir, "c")}},
		{filepath.Join(dir, "new", "deeper"), filepath.Join(dir, "new", "deeper"), nil, nil},
		// Directories that ".." leaves are not on the real path.
		{dir + "/a/b/../../c", filepath.Join(dir, "c"), nil, []string{filepath.Join(dir, "a"), filepath.Join(dir, "a", "b")}},
	}
	for _, tt := range tests {
		got, err := tracePath(tt.path)
		if err != nil {
			t.Fatalf("tracePath(%q): %v", tt.path, err)
		}
		if got.real != tt.wantReal || !slices.Equal(got.links, tt.wantLinks) || !slices.Equal(got.detours, tt.wantDetours) {
			t.Errorf("tracePath(%q) = %+v, want real %q links %q detours %q", tt.path, got, tt.wantReal, tt.wantLinks, tt.wantDetours)
		}
	}
	for _, bad := range []string{"relative", dir + "/new/../x"} {
		if _, err := tracePath(bad); err == nil {
			t.Errorf("tracePath(%q) = nil error, want it refused", bad)
		}
	}
}

func TestTracePathResolves(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir+"/sub", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/file", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for l, target := range map[string]string{
		"link":     dir + "/sub",
		"linkfile": "file",
		"chain1":   dir + "/chain2",
		"chain2":   "sub",
		"dangling": "missing/x",
		"dotmiss":  "missing/../y",
		"relup":    "sub/../file",
		"loopa":    "loopb",
		"loopb":    "loopa",
		"filedots": "file/..",
	} {
		if err := os.Symlink(target, dir+"/"+l); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name      string
		path      string
		want      string
		wantLinks []string
		// exists marks paths that EvalSymlinks must resolve to the same file.
		exists  bool
		wantErr error
		anyErr  bool
	}{
		{name: "directory", path: dir + "/sub", want: dir + "/sub", exists: true},
		{name: "dot and empty components", path: dir + "//sub/./", want: dir + "/sub", exists: true},
		{name: "parent of a directory", path: dir + "/sub/../sub", want: dir + "/sub", exists: true},
		{name: "link then parent", path: dir + "/link/..", want: dir, wantLinks: []string{dir + "/link"}, exists: true},
		{name: "link to a file", path: dir + "/linkfile", want: dir + "/file", wantLinks: []string{dir + "/linkfile"}, exists: true},
		{name: "absolute then relative link chain", path: dir + "/chain1", want: dir + "/sub", wantLinks: []string{dir + "/chain1", dir + "/chain2"}, exists: true},
		{name: "relative target with parent", path: dir + "/relup", want: dir + "/file", wantLinks: []string{dir + "/relup"}, exists: true},
		{name: "missing multi-component target", path: dir + "/missing/a/b", want: dir + "/missing/a/b"},
		{name: "missing target ignores dot and empty", path: dir + "/missing//a/./b/", want: dir + "/missing/a/b"},
		{name: "dangling link", path: dir + "/dangling", want: dir + "/missing/x", wantLinks: []string{dir + "/dangling"}},
		{name: "missing then parent", path: dir + "/missing/../file", anyErr: true},
		{name: "missing then trailing parent", path: dir + "/missing/..", anyErr: true},
		{name: "dangling link target with parent", path: dir + "/dotmiss", anyErr: true},
		{name: "file then slash", path: dir + "/file/", wantErr: syscall.ENOTDIR},
		{name: "file then dot", path: dir + "/file/.", wantErr: syscall.ENOTDIR},
		{name: "file then parent", path: dir + "/file/..", wantErr: syscall.ENOTDIR},
		{name: "file then name", path: dir + "/file/x", wantErr: syscall.ENOTDIR},
		{name: "link to a file then slash", path: dir + "/linkfile/", wantErr: syscall.ENOTDIR},
		{name: "link target of file then parent", path: dir + "/filedots", wantErr: syscall.ENOTDIR},
		{name: "link loop", path: dir + "/loopa", anyErr: true},
		{name: "root", path: "/", want: "/", exists: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tracePath(tt.path)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("tracePath(%q) error = %v, want %v", tt.path, err, tt.wantErr)
				}
				return
			case tt.anyErr:
				if err == nil {
					t.Fatalf("tracePath(%q) = %q, nil, want an error", tt.path, got.real)
				}
				return
			case err != nil:
				t.Fatal(err)
			}
			if got.real != tt.want {
				t.Errorf("tracePath(%q).real = %q, want %q", tt.path, got.real, tt.want)
			}
			if !slices.Equal(got.links, tt.wantLinks) {
				t.Errorf("tracePath(%q).links = %q, want %q", tt.path, got.links, tt.wantLinks)
			}
			if !tt.exists {
				return
			}
			if want, err := filepath.EvalSymlinks(tt.path); err != nil || want != got.real {
				t.Errorf("EvalSymlinks(%q) = %q, %v; want %q", tt.path, want, err, got.real)
			}
		})
	}
}

func TestCheckBuildInputsCaseInsensitiveAlias(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "WORK")
	if _, err := os.Stat(alias); err != nil {
		t.Skip("the file system of the temporary directory is case-sensitive")
	}
	inputs := []buildInput{{kind: inputDockerfile, path: filepath.Join(work, "Dockerfile")}}
	err = checkBuildInputs("app", inputs, []workspaceShare{{workspace: "app", share: vm.Share{HostPath: alias}}})
	if err == nil {
		t.Fatal("checkBuildInputs() = nil, want the share spelled in other case to count")
	}
	assertContains(t, err.Error(), "lies in the read-write share "+alias)
}

// TestCheckBuildInputsCaseInsensitive pins that a share and an input spelled
// with different case conflict on a case-insensitive filesystem. It skips on
// a case-sensitive one.
func TestCheckBuildInputsCaseInsensitive(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir+"/Build", 0o750); err != nil {
		t.Fatal(err)
	}
	physical, err := os.Stat(dir + "/Build")
	if err != nil {
		t.Fatal(err)
	}
	probe, err := os.Stat(dir + "/build")
	switch {
	case errors.Is(err, os.ErrNotExist):
		t.Skip("the temporary directory is on a case-sensitive filesystem")
	case err != nil:
		t.Fatal(err)
	case !os.SameFile(physical, probe):
		t.Skip("the temporary directory is on a filesystem that does not fold case")
	}

	var (
		work    = dir + "/Work"
		share   = work + "/Share"
		trusted = work + "/Trusted"
	)
	writeBuildInputTree(t,
		[]string{share + "/Sub", share + "/Same", trusted + "/ctx", work + "/Share2"},
		map[string]string{
			share + "/Dockerfile":       "FROM share\n",
			share + "/Same/Dockerfile":  "FROM same\n",
			trusted + "/Dockerfile":     "FROM trusted\n",
			work + "/Share2/Dockerfile": "FROM share2\n",
		})
	if err := os.Symlink(trusted+"/ctx", share+"/Link"); err != nil {
		t.Fatal(err)
	}

	rw := []workspaceShare{{workspace: "app", share: vm.Share{HostPath: share}}}
	ro := []workspaceShare{{workspace: "app", share: vm.Share{HostPath: share, ReadOnly: true}}}
	file := func(p string) []buildInput { return []buildInput{{kind: inputDockerfile, path: p}} }
	ctx := func(p string) []buildInput { return []buildInput{{kind: inputContext, path: p, dir: true}} }

	tests := []struct {
		name    string
		inputs  []buildInput
		exports []workspaceShare
		wantErr string
	}{
		{"existing input in a share spelled with other case", file(work + "/share/Dockerfile"), rw, "lies in the read-write share"},
		{"existing input in a subdirectory spelled with other case", file(work + "/SHARE/same/Dockerfile"), rw, "lies in the read-write share"},
		{"missing input suffix in a share spelled with other case", file(work + "/share/Missing/Dockerfile"), rw, "lies in the read-write share"},
		{"context equal to the share with other case", ctx(work + "/share"), rw, "lies in the read-write share"},
		{"context above the share with other case", ctx(work), rw, "contains the read-write share"},
		{"context above the share spelled with other case", ctx(dir + "/work"), rw, "contains the read-write share"},
		{"guest link reached through the share with other case", file(work + "/share/Link/Dockerfile"), rw, "symbolic link"},
		{"guest link spelled with other case", file(work + "/Share/link/Dockerfile"), rw, "symbolic link"},
		{"replaceable directory reached through the share with other case", file(work + "/share/Sub/../../Trusted/Dockerfile"), rw, "read-write share"},
		{"input beside the share", file(trusted + "/Dockerfile"), rw, ""},
		{"input beside the share spelled with other case", file(work + "/trusted/Dockerfile"), rw, ""},
		{"input in a sibling that shares the name prefix", file(work + "/share2/Dockerfile"), rw, ""},
		{"context equal to a sibling that shares the name prefix", ctx(work + "/SHARE2"), rw, ""},
		{"read-only share with other case", file(work + "/share/Dockerfile"), ro, ""},
		{"read-only share and replaceable directory with other case", file(work + "/share/Sub/../../Trusted/Dockerfile"), ro, ""},
		{"no shares and other case", ctx(work + "/share"), nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for _, in := range tt.inputs {
				if _, err := os.Stat(in.path); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			err := checkBuildInputs("app", tt.inputs, tt.exports)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkBuildInputs() = nil, want %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestStartLock(t *testing.T) {
	t.Parallel()
	stateDir := filepath.Join(t.TempDir(), "workspaces", "app")
	if held, err := startLockHeld(stateDir); err != nil || held {
		t.Fatalf("startLockHeld() before any start = %v, %v; want false", held, err)
	}
	lock, err := holdStartLock(stateDir, "app")
	if err != nil {
		t.Fatal(err)
	}
	if held, err := startLockHeld(stateDir); err != nil || !held {
		t.Fatalf("startLockHeld() during a start = %v, %v; want true", held, err)
	}
	if _, err := holdStartLock(stateDir, "app"); err == nil {
		t.Fatal("holdStartLock() during a start = nil error, want the second start refused")
	} else {
		assertContains(t, err.Error(), "being started by another jailoc process")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if held, err := startLockHeld(stateDir); err != nil || held {
		t.Fatalf("startLockHeld() after the start = %v, %v; want false", held, err)
	}
}

func TestLiveWorkspaces(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if got, err := liveWorkspaces(filepath.Join(root, "missing"), ""); err != nil || len(got) != 0 {
		t.Fatalf("liveWorkspaces() without VMs = %v, %v; want none", got, err)
	}
	ws := func(name string) string { return filepath.Join(root, "workspaces", name) }
	guest := func(name string) []workspaceShare {
		return []workspaceShare{
			{workspace: name, share: vm.Share{HostPath: vm.GuestDataDir(ws(name))}, state: ws(name)},
			{workspace: name, share: vm.Share{HostPath: vm.DesktopFramesDir(ws(name))}, state: ws(name)},
			{workspace: name, share: vm.Share{HostPath: vm.BootRootDir(ws(name))}, state: ws(name)},
		}
	}
	// The runner files of a VM that runs follow its spec; those of a start
	// follow its record.
	files := func(name string, docker bool) []workspaceShare {
		return exactFiles(name, ws(name), vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindWorkspace, StateDir: ws(name), Docker: docker}))
	}
	fakeWorkspaceSpec(t, root, "a", os.Getpid(), vm.Spec{Docker: true, Shares: []vm.Share{{HostPath: "/x", GuestPath: "/x"}, {HostPath: "/y", GuestPath: "/y", ReadOnly: true}}})
	fakeWorkspaceVM(t, root, "stopped", 0, vm.Share{HostPath: "/z", GuestPath: "/z"})
	fakeWorkspaceVM(t, root, "self", os.Getpid(), vm.Share{HostPath: "/s", GuestPath: "/s"})
	// The supervisor is gone, but its runner still serves the shares.
	fakeWorkspaceVM(t, root, "orphan", 0, vm.Share{HostPath: "/o", GuestPath: "/o"})
	if err := os.MkdirAll(filepath.Join(ws("orphan"), "microvm"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := []byte(`{"version":1,"active":true,"pid":` + strconv.Itoa(os.Getpid()) + `}`)
	if err := os.WriteFile(filepath.Join(ws("orphan"), "microvm", "go-microvm-state.json"), runner, 0o600); err != nil {
		t.Fatal(err)
	}
	orphanShares := []vm.Share{{HostPath: "/o", GuestPath: "/o"}}
	if err := writeAdmission(ws("orphan"), orphanShares, vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindWorkspace, StateDir: ws("orphan")}), nil); err != nil {
		t.Fatal(err)
	}
	// A start that has not booted its VM yet, from another configuration.
	input := buildInput{kind: inputDockerfile, path: "/elsewhere/Dockerfile"}
	bootingFiles := vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindWorkspace, StateDir: ws("booting"), StateDisk: true})
	fakeStartingWorkspace(t, root, "booting", []vm.Share{{HostPath: "/b", GuestPath: "/b"}}, bootingFiles, []buildInput{input})
	// A record of an earlier start, which no longer counts.
	if err := writeAdmission(ws("stopped"), []vm.Share{{HostPath: "/z"}}, nil, []buildInput{input}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "workspaces", "a.reload.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := liveWorkspaces(root, "self")
	if err != nil {
		t.Fatal(err)
	}
	want := []liveWorkspace{
		{name: "a", exports: slices.Concat([]workspaceShare{
			{workspace: "a", share: vm.Share{HostPath: "/x", GuestPath: "/x"}},
			{workspace: "a", share: vm.Share{HostPath: "/y", GuestPath: "/y", ReadOnly: true}},
		}, guest("a"), files("a", true))},
		{name: "booting", exports: slices.Concat([]workspaceShare{{workspace: "booting", share: vm.Share{HostPath: "/b", GuestPath: "/b"}}}, guest("booting"), exactFiles("booting", ws("booting"), bootingFiles)), inputs: []buildInput{input}},
		{name: "orphan", exports: slices.Concat([]workspaceShare{{workspace: "orphan", share: vm.Share{HostPath: "/o", GuestPath: "/o"}}}, guest("orphan"), files("orphan", false))},
	}
	if len(got) != len(want) {
		t.Fatalf("liveWorkspaces() = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].name != want[i].name || !slices.Equal(got[i].exports, want[i].exports) || !slices.Equal(got[i].inputs, want[i].inputs) {
			t.Errorf("liveWorkspaces()[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// A live VM without a spec could share anything.
	if err := os.MkdirAll(ws("broken"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(vm.State{PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(ws("broken")), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := liveWorkspaces(root, "self"); err == nil {
		t.Fatal("liveWorkspaces() with a live VM without a spec = nil error")
	}
	if err := os.WriteFile(vm.StateFile(ws("broken")), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := liveWorkspaces(root, "self"); err == nil {
		t.Fatal("liveWorkspaces() with an unreadable state = nil error")
	}
}

func TestLiveWorkspacesStateEntries(t *testing.T) {
	t.Parallel()
	stateDir := func(root string) string { return filepath.Join(root, "workspaces", "app") }
	// linkEntry makes the state entry of workspace app a symbolic link.
	linkEntry := func(t *testing.T, root, target string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(stateDir(root)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, stateDir(root)); err != nil {
			t.Fatal(err)
		}
	}
	// linkState points it at a directory elsewhere, the way startup and spec
	// writes follow it.
	linkState := func(t *testing.T, root string) {
		t.Helper()
		target := filepath.Join(t.TempDir(), "app")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		linkEntry(t, root, target)
	}
	tests := []struct {
		name    string
		except  string
		setup   func(t *testing.T, root string)
		want    []string
		wantErr bool
	}{
		{name: "symlinked state of a running VM", setup: func(t *testing.T, root string) {
			linkState(t, root)
			fakeWorkspaceVM(t, root, "app", os.Getpid(), vm.Share{HostPath: "/x", GuestPath: "/x"})
		}, want: []string{"app"}},
		{name: "symlinked state of a starting VM keeps its sibling start lock", setup: func(t *testing.T, root string) {
			linkState(t, root)
			fakeStartingWorkspace(t, root, "app", []vm.Share{{HostPath: "/b", GuestPath: "/b"}}, nil, nil)
		}, want: []string{"app"}},
		{name: "symlinked state of a stopped VM", setup: func(t *testing.T, root string) {
			linkState(t, root)
			fakeWorkspaceVM(t, root, "app", 0, vm.Share{HostPath: "/x", GuestPath: "/x"})
		}},
		{name: "symlink to a file", setup: func(t *testing.T, root string) {
			target := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(target, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			linkEntry(t, root, target)
		}},
		{name: "regular file", setup: func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Dir(stateDir(root)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stateDir(root), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "broken symlink", setup: func(t *testing.T, root string) {
			linkEntry(t, root, filepath.Join(t.TempDir(), "missing"))
		}, wantErr: true},
		{name: "symlink loop", setup: func(t *testing.T, root string) {
			linkEntry(t, root, stateDir(root))
		}, wantErr: true},
		{name: "broken symlink of the excepted workspace", except: "app", setup: func(t *testing.T, root string) {
			linkEntry(t, root, filepath.Join(t.TempDir(), "missing"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			tt.setup(t, root)
			got, err := liveWorkspaces(root, tt.except)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("liveWorkspaces() = %+v, nil error; want an error", got)
				}
				assertContains(t, err.Error(), stateDir(root))
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, l := range got {
				names = append(names, l.name)
			}
			if !slices.Equal(names, tt.want) {
				t.Errorf("liveWorkspaces() = %v, want %v", names, tt.want)
			}
		})
	}
}

// A workspace VM that runs went through admitVM, which records its start
// under the start lock the supervisor inherits. One that runs without the
// record has unknown build inputs and cannot be checked against, so it is
// refused with the way out; a start that has not reached the admission lock
// has no record yet, and a builder of an earlier jailoc has none for good.
func TestLiveWorkspacesMissingAdmission(t *testing.T) {
	t.Parallel()
	state := func(root, name string) string { return filepath.Join(root, "workspaces", name) }
	dropRecord := func(t *testing.T, root, name string) {
		t.Helper()
		if err := os.Remove(filepath.Join(state(root, name), admissionFile)); err != nil {
			t.Fatal(err)
		}
	}
	share := vm.Share{HostPath: "/x", GuestPath: "/x"}
	tests := []struct {
		name        string
		setup       func(t *testing.T, root string)
		want        []string
		wantExports bool // the first live VM exports its spec shares
		wantErr     []string
	}{
		{name: "running with its record", setup: func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "other", os.Getpid(), share)
		}, want: []string{"other"}},
		{name: "running without its record", setup: func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "other", os.Getpid(), share)
			dropRecord(t, root, "other")
		}, wantErr: []string{`workspace "other": the running VM has no admission record`, "stop it with `jailoc down other`, then start it again with `jailoc up other`"}},
		{name: "orphaned runner without its record", setup: func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "other", 0, share)
			fakeOrphanRunner(t, state(root, "other"), os.Getpid())
		}, wantErr: []string{`workspace "other": the running VM has no admission record`, "`jailoc down other`", "`jailoc up other`"}},
		{name: "start that has not reached the admission lock", setup: func(t *testing.T, root string) {
			if err := os.MkdirAll(state(root, "other"), 0o700); err != nil {
				t.Fatal(err)
			}
			lock, err := holdStartLock(state(root, "other"), "other")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lock.Close() })
		}, want: []string{"other"}},
		{name: "stopped without a record", setup: func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "other", 0, share)
		}},
		{name: "builder of an earlier jailoc without a record", setup: func(t *testing.T, root string) {
			fakeBuilderVM(t, sharedBuilderDir(root), os.Getpid())
		}, want: []string{builderLabel("")}, wantExports: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := realTempDir(t)
			tt.setup(t, root)
			live, err := liveWorkspaces(root, "app")
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatalf("liveWorkspaces() = %v, nil error; want the running VM refused", liveNames(live))
				}
				for _, want := range tt.wantErr {
					assertContains(t, err.Error(), want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(liveNames(live), tt.want) {
				t.Fatalf("liveWorkspaces() = %v, want %v", liveNames(live), tt.want)
			}
			for _, l := range live {
				if len(l.inputs) != 0 {
					t.Errorf("live %q has build inputs %+v, want none", l.name, l.inputs)
				}
			}
			if tt.wantExports && len(live[0].exports) == 0 {
				t.Errorf("live %q exports nothing, want what its spec shares", live[0].name)
			}
		})
	}
}

// The refusal reaches the start of another workspace, whatever its shares: the
// live VM is configured elsewhere, and its shares do not conflict.
func TestCheckVMAdmissionRunningWithoutRecord(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	fakeWorkspaceVM(t, root, "other", os.Getpid(), vm.Share{HostPath: t.TempDir(), GuestPath: "/o"})
	ws := &workspace.Resolved{Name: "app"}
	proposed := []vm.Share{{HostPath: t.TempDir(), GuestPath: "/p"}}
	if err := checkVMAdmission(&config.Config{}, ws, proposed, nil, root); err != nil {
		t.Fatalf("checkVMAdmission() beside a running VM with its record = %v, want nil", err)
	}
	if err := os.Remove(filepath.Join(root, "workspaces", "other", admissionFile)); err != nil {
		t.Fatal(err)
	}
	before := stateFiles(t, root)
	err := checkVMAdmission(&config.Config{}, ws, proposed, nil, root)
	if err == nil {
		t.Fatal("checkVMAdmission() beside a running VM without its record = nil, want the start refused")
	}
	assertContains(t, err.Error(), `workspace "app": workspace "other": the running VM has no admission record`)
	assertContains(t, err.Error(), "stop it with `jailoc down other`, then start it again with `jailoc up other`")
	if !maps.Equal(before, stateFiles(t, root)) {
		t.Error("checkVMAdmission() changed the records")
	}
}

func TestCheckBuildAdmission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	trusted := filepath.Join(dir, "trusted")
	for _, d := range []string{project, trusted} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	dockerfile := filepath.Join(trusted, "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	busy := t.TempDir()
	fakeWorkspaceVM(t, busy, "other", os.Getpid(), vm.Share{HostPath: trusted, GuestPath: trusted})
	starting := t.TempDir()
	fakeStartingWorkspace(t, starting, "other", []vm.Share{{HostPath: trusted, GuestPath: trusted}}, nil, nil)
	tests := []struct {
		name    string
		ws      workspace.Resolved
		shares  []vm.Share
		root    string
		wantErr []string
	}{
		{
			name:   "inputs outside every share",
			ws:     workspace.Resolved{Name: "app", Dockerfile: dockerfile},
			shares: []vm.Share{{HostPath: project, GuestPath: project}},
			root:   t.TempDir(),
		},
		{
			name:    "own read-write share",
			ws:      workspace.Resolved{Name: "app", Dockerfile: dockerfile},
			shares:  []vm.Share{{HostPath: trusted, GuestPath: trusted}},
			root:    t.TempDir(),
			wantErr: []string{`Dockerfile ` + dockerfile + ` of workspace "app" lies in the read-write share ` + trusted + ` of workspace "app"`},
		},
		{
			name:   "own read-only share",
			ws:     workspace.Resolved{Name: "app", Dockerfile: dockerfile},
			shares: []vm.Share{{HostPath: trusted, GuestPath: trusted, ReadOnly: true}},
			root:   t.TempDir(),
		},
		{
			name:    "share of a running workspace",
			ws:      workspace.Resolved{Name: "app", Dockerfile: dockerfile},
			root:    busy,
			wantErr: []string{`of workspace "other"`, "jailoc down"},
		},
		{
			name:    "share of a starting workspace",
			ws:      workspace.Resolved{Name: "app", Dockerfile: dockerfile},
			root:    starting,
			wantErr: []string{`of workspace "other"`},
		},
		{
			name:   "image used directly",
			ws:     workspace.Resolved{Name: "app", Image: "registry.example.com/app:1"},
			shares: []vm.Share{{HostPath: trusted, GuestPath: trusted}},
			root:   busy,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			live, err := liveWorkspaces(tt.root, tt.ws.Name)
			if err != nil {
				t.Fatal(err)
			}
			exports := workspaceExports(tt.ws.Name, filepath.Join(tt.root, "workspaces", tt.ws.Name), tt.shares, nil)
			err = checkBuildAdmission(&config.Config{}, &tt.ws, exports, live)
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkBuildAdmission() = nil, want %q", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				assertContains(t, err.Error(), want)
			}
		})
	}
}

func TestCheckShareExposure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	trusted := filepath.Join(dir, "trusted")
	self := filepath.Join(dir, "self")
	for _, d := range []string{trusted, self} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Workspaces: map[string]config.Workspace{
		"app":    {Dockerfile: filepath.Join(trusted, "Dockerfile")},
		"remote": {Dockerfile: "https://example.com/Dockerfile"},
		"image":  {Image: "registry.example.com/image:1"},
		"self":   {Dockerfile: filepath.Join(self, "Dockerfile")},
	}}
	share := func(host string, ro bool) []workspaceShare {
		return []workspaceShare{{workspace: "self", share: vm.Share{HostPath: host, GuestPath: host, ReadOnly: ro}}}
	}

	err := checkShareExposure(cfg, share(dir, false), "self", nil)
	if err == nil {
		t.Fatal("checkShareExposure() = nil, want the inputs of workspace app")
	}
	assertContains(t, err.Error(), `build context `+trusted+` of workspace "app" lies in the read-write share `+dir+` of workspace "self"`)
	if strings.Contains(err.Error(), `of workspace "self" lies`) {
		t.Errorf("checkShareExposure() = %q, want the skipped workspace left out", err)
	}

	if err := checkShareExposure(cfg, share(dir, false), "", nil); err == nil || !strings.Contains(err.Error(), `Dockerfile `+filepath.Join(self, "Dockerfile")+` of workspace "self"`) {
		t.Errorf("checkShareExposure() without skip = %v, want the inputs of workspace self", err)
	}
	if err := checkShareExposure(cfg, share(dir, true), "self", nil); err != nil {
		t.Errorf("checkShareExposure() with a read-only share = %v, want nil", err)
	}
	if err := checkShareExposure(cfg, share(self, false), "self", nil); err != nil {
		t.Errorf("checkShareExposure() with an unrelated share = %v, want nil", err)
	}

	// A workspace another configuration starts counts by its record.
	elsewhere := filepath.Join(self, "elsewhere.Dockerfile")
	live := []liveWorkspace{{name: "foreign", inputs: []buildInput{{kind: inputDockerfile, path: elsewhere}}}}
	if err := checkShareExposure(cfg, share(self, false), "self", live); err == nil || !strings.Contains(err.Error(), `Dockerfile `+elsewhere+` of workspace "foreign"`) {
		t.Errorf("checkShareExposure() with a starting workspace = %v, want its recorded inputs", err)
	}
}

func TestAdmissionProtectsVMState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		path     string
		live     bool
		readOnly bool
		blocked  bool
	}{
		{name: "own state", path: "workspaces/app", blocked: true},
		{name: "future builder state", path: "builder/microvm", blocked: true},
		{name: "relocated workspace state", path: "../external/microvm", blocked: true},
		{name: "live export", path: "../external", live: true, blocked: true},
		{name: "read-only relocated state", path: "../external", readOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			root := filepath.Join(base, "state")
			for _, p := range []string{filepath.Join(root, "workspaces"), filepath.Join(base, "external")} {
				if err := os.MkdirAll(p, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(filepath.Join(base, "external"), filepath.Join(root, "workspaces", "relocated")); err != nil {
				t.Fatal(err)
			}
			shares := []vm.Share{{HostPath: filepath.Join(root, tc.path), GuestPath: "/mnt", ReadOnly: tc.readOnly}}
			if tc.live {
				fakeWorkspaceVM(t, root, "other", os.Getpid(), shares...)
				shares = nil
			}
			cfg, ws := &config.Config{}, &workspace.Resolved{Name: "app"}
			spec := vm.Spec{Kind: vm.KindBuilder, StateDir: sharedBuilderDir(root), Shares: shares}
			for name, err := range map[string]error{
				"workspace": checkVMAdmission(cfg, ws, shares, nil, root),
				"builder":   checkBuilderAdmission(cfg, ws, spec, nil, builderLabel(""), root),
			} {
				if !tc.blocked && err != nil {
					t.Errorf("%s admission: %v", name, err)
				}
				if tc.blocked && (err == nil || !strings.Contains(err.Error(), "overlaps the VM state directory")) {
					t.Errorf("%s admission = %v, want VM state overlap refused", name, err)
				}
			}
		})
	}
}

func TestCheckVMAdmission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	own := filepath.Join(dir, "own")
	other := filepath.Join(dir, "other")
	for _, d := range []string{own, other} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Workspaces: map[string]config.Workspace{
		"app":   {Dockerfile: filepath.Join(own, "Dockerfile")},
		"other": {Dockerfile: filepath.Join(other, "Dockerfile")},
	}}
	ws := &workspace.Resolved{Name: "app", Dockerfile: filepath.Join(own, "Dockerfile")}
	err := checkVMAdmission(cfg, ws, []vm.Share{{HostPath: dir, GuestPath: dir}}, nil, t.TempDir())
	if err == nil {
		t.Fatal("checkVMAdmission() = nil, want both workspaces' inputs")
	}
	assertContains(t, err.Error(), `Dockerfile `+filepath.Join(own, "Dockerfile")+` of workspace "app"`)
	assertContains(t, err.Error(), `Dockerfile `+filepath.Join(other, "Dockerfile")+` of workspace "other"`)
	assertContains(t, err.Error(), buildInputsRemedy)
	if strings.Contains(err.Error(), sharePathRemedy) {
		t.Errorf("checkVMAdmission() = %q, want no nested share advice without a nested share", err)
	}
	if err := checkVMAdmission(cfg, ws, []vm.Share{{HostPath: dir, GuestPath: dir, ReadOnly: true}}, nil, t.TempDir()); err != nil {
		t.Errorf("checkVMAdmission() with a read-only share = %v, want nil", err)
	}

	// The guest data directory of the VM is a read-write export too.
	root := t.TempDir()
	inGuest := filepath.Join(vm.GuestDataDir(filepath.Join(root, "workspaces", "app")), "Dockerfile")
	err = checkVMAdmission(&config.Config{}, &workspace.Resolved{Name: "app", Dockerfile: inGuest}, nil, nil, root)
	if err == nil {
		t.Fatal("checkVMAdmission() with a Dockerfile in the guest data directory = nil, want it refused")
	}
	assertContains(t, err.Error(), "lies in the read-write share "+vm.GuestDataDir(filepath.Join(root, "workspaces", "app")))

	// So is the writable root file system it boots from.
	inBoot := filepath.Join(vm.BootRootDir(filepath.Join(root, "workspaces", "app")), "Dockerfile")
	err = checkVMAdmission(&config.Config{}, &workspace.Resolved{Name: "app", Dockerfile: inBoot}, nil, nil, root)
	if err == nil {
		t.Fatal("checkVMAdmission() with a Dockerfile in the boot root = nil, want it refused")
	}
	assertContains(t, err.Error(), "lies in the read-write share "+vm.BootRootDir(filepath.Join(root, "workspaces", "app")))
}

// fakeOrphanRunner records a VM runner with pid in the go-microvm state of
// stateDir.
func fakeOrphanRunner(t *testing.T, stateDir string, pid int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(stateDir, "microvm"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := []byte(`{"version":1,"active":true,"pid":` + strconv.Itoa(pid) + `}`)
	if err := os.WriteFile(filepath.Join(stateDir, "microvm", "go-microvm-state.json"), runner, 0o600); err != nil {
		t.Fatal(err)
	}
}

// stateFiles returns the content of every file under dir by relative path.
func stateFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p) //nolint:gosec // G304: test fixture path
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		files[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A replacement waits for both processes of the earlier VM: either one keeps
// serving its shares, whatever the new start proposes.
func TestCheckVMAdmissionEarlierVM(t *testing.T) {
	t.Parallel()
	own := t.TempDir()
	proposed := []vm.Share{{HostPath: t.TempDir(), GuestPath: "/p"}}
	ws := &workspace.Resolved{Name: "app"}
	tests := []struct {
		name    string
		setup   func(t *testing.T, root string)
		refused bool
	}{
		{"supervisor alive", func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "app", os.Getpid(), vm.Share{HostPath: own, GuestPath: own})
		}, true},
		{"runner alive without a supervisor", func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "app", 0, vm.Share{HostPath: own, GuestPath: own})
			fakeOrphanRunner(t, filepath.Join(root, "workspaces", "app"), os.Getpid())
		}, true},
		{"both alive", func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "app", os.Getpid(), vm.Share{HostPath: own, GuestPath: own})
			fakeOrphanRunner(t, filepath.Join(root, "workspaces", "app"), os.Getpid())
		}, true},
		{"both gone", func(t *testing.T, root string) {
			fakeWorkspaceVM(t, root, "app", 0, vm.Share{HostPath: own, GuestPath: own})
		}, false},
		{"no earlier VM", func(*testing.T, string) {}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			tt.setup(t, root)
			before := stateFiles(t, root)
			err := checkVMAdmission(&config.Config{}, ws, proposed, nil, root)
			if !maps.Equal(before, stateFiles(t, root)) {
				t.Error("checkVMAdmission() changed the records of the earlier VM")
			}
			if !tt.refused {
				if err != nil {
					t.Fatalf("checkVMAdmission() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("checkVMAdmission() = nil, want the earlier VM refused")
			}
			assertContains(t, err.Error(), "the earlier VM still runs")
			assertContains(t, err.Error(), "host process tools")
		})
	}
}

// The early admission of a start refuses an earlier VM before it records
// anything, so the records of that VM stay as they are.
func TestAdmitVMRefusesEarlierVM(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	own := t.TempDir()
	fakeWorkspaceVM(t, vmRootDir(), "app", 0, vm.Share{HostPath: own, GuestPath: own})
	fakeOrphanRunner(t, vmStateDir("app"), os.Getpid())
	before := stateFiles(t, vmStateDir("app"))
	shares := []vm.Share{{HostPath: t.TempDir(), GuestPath: "/p"}}
	lock, err := admitVM(t.Context(), &config.Config{}, &workspace.Resolved{Name: "app"}, shares)
	if err == nil {
		_ = lock.Close()
		t.Fatal("admitVM() with an earlier runner alive = nil error, want the start refused")
	}
	assertContains(t, err.Error(), "the earlier VM still runs")
	if !maps.Equal(before, stateFiles(t, vmStateDir("app"))) {
		t.Error("admitVM() changed the records of the earlier VM")
	}
	if _, err := os.Stat(filepath.Join(vmStateDir("app"), admissionFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("admitVM() recorded an admission for a refused start: %v", err)
	}
	release, err := holdStartLock(vmStateDir("app"), "app")
	if err != nil {
		t.Fatalf("start lock after the refused start: %v", err)
	}
	_ = release.Close()
}

func TestCheckExportPaths(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "work")
	target := filepath.Join(dir, "target")
	for _, d := range []string{filepath.Join(work, "sub"), target} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	share := func(name, host string) workspaceShare {
		return workspaceShare{workspace: name, share: vm.Share{HostPath: host, GuestPath: "/g"}}
	}
	others := []workspaceShare{share("a", work)}
	tests := []struct {
		name    string
		exports []workspaceShare
		wantErr string
	}{
		{"nested share", []workspaceShare{share("b", filepath.Join(work, "sub"))}, `the read-write share ` + filepath.Join(work, "sub") + ` of workspace "b" lies in the read-write share ` + work + ` of workspace "a"`},
		{"disjoint share", []workspaceShare{share("b", target)}, ""},
		{"read-only nested share", []workspaceShare{{workspace: "b", share: vm.Share{HostPath: filepath.Join(work, "sub"), ReadOnly: true}}}, ""},
		{"same share", []workspaceShare{share("b", work)}, ""},
		{"share through a link in another share", []workspaceShare{share("b", filepath.Join(work, "link"))}, `the read-write share ` + filepath.Join(work, "link") + ` of workspace "b" runs through the symbolic link "` + filepath.Join(work, "link") + `" inside the read-write share ` + work + ` of workspace "a"`},
		{"share through a detour in another share", []workspaceShare{share("b", work+"/sub/../../target")}, `runs through "` + filepath.Join(work, "sub") + `" inside the read-write share ` + work},
		{"read-only share through a link", []workspaceShare{{workspace: "b", share: vm.Share{HostPath: filepath.Join(work, "link"), ReadOnly: true}}}, ""},
		{"own share through a link", []workspaceShare{share("a", filepath.Join(work, "link"))}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkExportPaths(tt.exports, others)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkExportPaths() = nil, want %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}

	// checkVMAdmission checks both directions against live workspaces.
	root := t.TempDir()
	fakeWorkspaceVM(t, root, "a", os.Getpid(), vm.Share{HostPath: work, GuestPath: "/w"})
	ws := &workspace.Resolved{Name: "b"}
	if err := checkVMAdmission(&config.Config{}, ws, []vm.Share{{HostPath: filepath.Join(work, "link"), GuestPath: "/l"}}, nil, root); err == nil {
		t.Error("checkVMAdmission() with a share through a link of a running workspace = nil, want it refused")
	}
	root = t.TempDir()
	fakeWorkspaceVM(t, root, "a", os.Getpid(), vm.Share{HostPath: filepath.Join(work, "link"), GuestPath: "/l"})
	if err := checkVMAdmission(&config.Config{}, ws, []vm.Share{{HostPath: work, GuestPath: "/w"}}, nil, root); err == nil {
		t.Error("checkVMAdmission() with a share holding a link a running workspace exports through = nil, want it refused")
	}

	// A share inside the root of another running workspace is refused in
	// both start orders; an exact shared root and a disjoint one are not.
	nested := filepath.Join(work, "sub")
	admission := []struct {
		name    string
		live    string
		share   string
		wantErr string
	}{
		{"new share inside a live root", work, nested, `the read-write share ` + nested + ` of workspace "b" lies in the read-write share ` + work + ` of workspace "a"`},
		{"live share inside a new root", nested, work, `the read-write share ` + nested + ` of workspace "a" lies in the read-write share ` + work + ` of workspace "b"`},
		{"same root", work, work, ""},
		{"disjoint roots", work, target, ""},
	}
	for _, tt := range admission {
		root := t.TempDir()
		fakeWorkspaceVM(t, root, "a", os.Getpid(), vm.Share{HostPath: tt.live, GuestPath: "/w"})
		err := checkVMAdmission(&config.Config{}, ws, []vm.Share{{HostPath: tt.share, GuestPath: "/s"}}, nil, root)
		if tt.wantErr == "" {
			if err != nil {
				t.Errorf("checkVMAdmission() %s = %v, want nil", tt.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("checkVMAdmission() %s = nil, want %q", tt.name, tt.wantErr)
			continue
		}
		assertContains(t, err.Error(), tt.wantErr)
		assertContains(t, err.Error(), sharePathRemedy)
		if strings.Contains(err.Error(), buildInputsRemedy) {
			t.Errorf("checkVMAdmission() %s = %q, want no build input advice without a build input conflict", tt.name, err)
		}
	}
}

func TestPurgeLock(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "app")
	fakeStartingWorkspace(t, root, "app", nil, nil, nil)
	if _, err := lockPurge(stateDir, "app"); err == nil {
		t.Fatal("lockPurge() during a start = nil error, want the purge refused")
	} else {
		assertContains(t, err.Error(), "being started by another jailoc process")
	}

	stateDir = filepath.Join(root, "workspaces", "idle")
	release, err := lockPurge(stateDir, "idle")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkVMGone(stateDir, "idle"); err != nil {
		t.Errorf("checkVMGone() without a VM = %v, want nil", err)
	}
	release()

	// A runner that outlived its supervisor still serves the shares.
	stateDir = filepath.Join(root, "workspaces", "orphan")
	if err := os.MkdirAll(filepath.Join(stateDir, "microvm"), 0o700); err != nil {
		t.Fatal(err)
	}
	runner := []byte(`{"version":1,"active":true,"pid":` + strconv.Itoa(os.Getpid()) + `}`)
	if err := os.WriteFile(filepath.Join(stateDir, "microvm", "go-microvm-state.json"), runner, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkVMGone(stateDir, "orphan"); err == nil {
		t.Fatal("checkVMGone() with a live runner = nil, want the purge refused")
	} else {
		assertContains(t, err.Error(), "still runs")
	}
}

func TestWarnBuildInputExposure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := t.TempDir()
	running := func(shares ...vm.Share) vm.Spec {
		return vm.Spec{Kind: vm.KindWorkspace, Workspace: "app", StateDir: filepath.Join(root, "workspaces", "app"), Shares: shares}
	}
	cfg := &config.Config{Workspaces: map[string]config.Workspace{
		"app": {Dockerfile: filepath.Join(dir, "Dockerfile")},
	}}
	var out bytes.Buffer
	warnBuildInputExposure(&out, cfg, "app", running(vm.Share{HostPath: dir, GuestPath: dir}), root)
	assertContains(t, out.String(), "WARNING")
	assertContains(t, out.String(), `of workspace "app" lies in the read-write share `+dir)
	assertContains(t, out.String(), "jailoc restart app")
	assertContains(t, out.String(), "check the exposed files")

	out.Reset()
	warnBuildInputExposure(&out, cfg, "app", running(vm.Share{HostPath: dir, GuestPath: dir, ReadOnly: true}), root)
	warnBuildInputExposure(&out, nil, "app", running(vm.Share{HostPath: dir, GuestPath: dir}), root)
	if out.Len() != 0 {
		t.Errorf("warnBuildInputExposure() = %q, want no warning", out.String())
	}
}

// TestWarnBuildInputExposureRunnerFiles pins that the warning covers the exact
// files the running spec's runner can write, such as its Docker disk, and only
// those the spec has.
func TestWarnBuildInputExposureRunnerFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	state := filepath.Join(root, "workspaces", "app")
	spec := vm.Spec{Kind: vm.KindWorkspace, Workspace: "app", StateDir: state, Docker: true}
	dockerDisk := vm.RunnerWritableFiles(spec)[0]
	writeBuildInputTree(t, []string{state}, map[string]string{dockerDisk: "disk"})
	// The context is elsewhere, so only the Dockerfile can conflict.
	cfg := &config.Config{Workspaces: map[string]config.Workspace{"other": {Dockerfile: dockerDisk, BuildContext: t.TempDir()}}}

	var out bytes.Buffer
	warnBuildInputExposure(&out, cfg, "app", spec, root)
	assertContains(t, out.String(), `of workspace "other" lies in the read-write share `+dockerDisk)
	assertContains(t, out.String(), "jailoc restart app")

	out.Reset()
	spec.Docker = false
	warnBuildInputExposure(&out, cfg, "app", spec, root)
	if out.Len() != 0 {
		t.Errorf("warnBuildInputExposure() without a Docker disk = %q, want no warning", out.String())
	}
}

// TestWorkspaceExports pins the exports of a VM: its shares, the guest data
// directory, the desktop frames directory, the boot root and the exact files
// its runner can write, in this order.
func TestWorkspaceExports(t *testing.T) {
	t.Parallel()
	state := "/state/app"
	share := vm.Share{HostPath: "/work", GuestPath: "/work"}
	files := []string{state + "/docker.img", state + "/microvm/vm.log"}
	got := workspaceExports("app", state, []vm.Share{share}, files)
	want := []workspaceShare{
		{workspace: "app", share: share},
		{workspace: "app", share: vm.Share{HostPath: vm.GuestDataDir(state)}, state: state},
		{workspace: "app", share: vm.Share{HostPath: vm.DesktopFramesDir(state)}, state: state},
		{workspace: "app", share: vm.Share{HostPath: vm.BootRootDir(state)}, state: state},
		{workspace: "app", share: vm.Share{HostPath: files[0]}, state: state, exactFile: true},
		{workspace: "app", share: vm.Share{HostPath: files[1]}, state: state, exactFile: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("workspaceExports() = %+v, want %+v", got, want)
	}
	if got := workspaceExports("app", state, nil, nil); len(got) != 3 {
		t.Errorf("workspaceExports() without shares and files = %+v, want the guest data directory, the desktop frames directory and the boot root", got)
	}
}

// exactFiles are files as the exact-file exports of workspace name, whose
// state directory is state.
func exactFiles(name, state string, files []string) []workspaceShare {
	out := make([]workspaceShare, 0, len(files))
	for _, f := range files {
		out = append(out, workspaceShare{workspace: name, share: vm.Share{HostPath: f}, state: state, exactFile: true})
	}
	return out
}

// TestPlannedRunnerFiles pins that the files reserved before the image is
// built are those of the spec the start boots: workspaceSpec, with the Docker
// disk configureVMDocker adds exactly when enable_docker is on.
func TestPlannedRunnerFiles(t *testing.T) {
	t.Parallel()
	oc, _ := agent.Lookup("opencode1")
	covered := []vm.Share{{GuestPath: guestUserCache}}
	for _, d := range oc.State {
		covered = append(covered, vm.Share{GuestPath: d.Path})
	}
	tests := []struct {
		name   string
		ws     workspace.Resolved
		shares []vm.Share
		want   int // runner files: vm.log plus the disks
	}{
		{"state and cache disks", workspace.Resolved{}, nil, 3},
		{"Docker disk", workspace.Resolved{EnableDocker: true}, nil, 4},
		{"tmp disk", workspace.Resolved{TmpStorage: config.TmpStorageDisk, TmpSizeBytes: 1 << 30}, nil, 4},
		{"every disk", workspace.Resolved{EnableDocker: true, TmpStorage: config.TmpStorageDisk, TmpSizeBytes: 1 << 30}, nil, 5},
		{"state and cache shared", workspace.Resolved{}, covered, 1},
		{"Docker disk only", workspace.Resolved{EnableDocker: true}, covered, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := tt.ws
			ws.Name, ws.Agent, ws.CPU, ws.Memory, ws.DockerDisk, ws.StateDisk, ws.CacheDisk = "test", oc, 2, "2G", "20g", "12g", "30g"
			spec, err := workspaceSpec(t.Context(), &ws, vmRuntimeFiles{}, "image", tt.shares, nil, nil)
			if err != nil {
				t.Fatalf("workspaceSpec: %v", err)
			}
			spec.Docker = ws.EnableDocker // configureVMDocker, whose image check passes
			want := vm.RunnerWritableFiles(spec)
			got := plannedRunnerFiles(&ws, tt.shares)
			if !slices.Equal(got, want) || len(got) != tt.want {
				t.Errorf("plannedRunnerFiles() = %v, want %v (%d files)", got, want, tt.want)
			}
		})
	}
}

// TestAdmitVMReservesRunnerFiles pins that the admission record, which other
// workspaces read while the VM builds and boots, reserves its runner files
// before the final spec exists, and that a record without them (written by an
// earlier jailoc) is still read.
func TestAdmitVMReservesRunnerFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oc, _ := agent.Lookup("opencode1")
	ws := &workspace.Resolved{Name: "app", Agent: oc, EnableDocker: true}
	shares := []vm.Share{{HostPath: t.TempDir(), GuestPath: "/p"}}
	lock, err := admitVM(t.Context(), &config.Config{}, ws, shares)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	rec, err := readAdmission(vmStateDir("app"))
	if err != nil {
		t.Fatal(err)
	}
	want := plannedRunnerFiles(ws, shares)
	if !slices.Equal(rec.WritableFiles, want) || !slices.Contains(want, filepath.Join(vmStateDir("app"), "docker.img")) {
		t.Errorf("admission record files = %v, want %v with the Docker disk", rec.WritableFiles, want)
	}

	legacy := filepath.Join(t.TempDir(), "legacy")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, admissionFile), []byte(`{"shares":[{"host_path":"/b","guest_path":"/b"}],"inputs":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err = readAdmission(legacy)
	if err != nil || len(rec.Shares) != 1 || len(rec.WritableFiles) != 0 {
		t.Errorf("readAdmission(legacy record) = %+v, %v; want its shares and no files", rec, err)
	}
}

// TestCheckVMAdmissionRunnerFiles pins that the runner files of the VM being
// admitted, of a running VM (from its spec) and of a starting VM (from its
// record) are exports like shares: a build input that is one of them is
// refused, and a file that no spec or record lists is not.
func TestCheckVMAdmissionRunnerFiles(t *testing.T) {
	t.Parallel()
	state := func(root, name string) string { return filepath.Join(root, "workspaces", name) }
	files := func(root, name string, docker bool) []string {
		return vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindWorkspace, StateDir: state(root, name), Docker: docker, StateDisk: true})
	}
	tests := []struct {
		name     string
		setup    func(t *testing.T, root string) // records the other workspace
		proposed func(root string) []string      // runner files of the candidate
		input    func(root string) string        // the Dockerfile of the candidate
		wantErr  bool
	}{
		{
			name: "Docker disk of a running VM",
			setup: func(t *testing.T, root string) {
				fakeWorkspaceSpec(t, root, "other", os.Getpid(), vm.Spec{Docker: true})
			},
			input: func(root string) string { return filepath.Join(state(root, "other"), "docker.img") }, wantErr: true,
		},
		{
			name:  "Docker disk the spec of a running VM does not have",
			setup: func(t *testing.T, root string) { fakeWorkspaceSpec(t, root, "other", os.Getpid(), vm.Spec{}) },
			input: func(root string) string { return filepath.Join(state(root, "other"), "docker.img") },
		},
		{
			name: "state disk of a starting VM",
			setup: func(t *testing.T, root string) {
				fakeStartingWorkspace(t, root, "other", nil, files(root, "other", false), nil)
			},
			input: func(root string) string { return filepath.Join(state(root, "other"), "state.img") }, wantErr: true,
		},
		{
			name: "runner log of a starting VM with a record of an earlier jailoc",
			setup: func(t *testing.T, root string) {
				fakeStartingWorkspace(t, root, "other", nil, nil, nil)
			},
			input: func(root string) string { return filepath.Join(state(root, "other"), "microvm", "vm.log") },
		},
		{
			name:     "Docker disk of the candidate",
			setup:    func(*testing.T, string) {},
			proposed: func(root string) []string { return files(root, "app", true) },
			input:    func(root string) string { return filepath.Join(state(root, "app"), "docker.img") }, wantErr: true,
		},
		{
			name:     "file the candidate does not reserve",
			setup:    func(*testing.T, string) {},
			proposed: func(root string) []string { return files(root, "app", false) },
			input:    func(root string) string { return filepath.Join(state(root, "app"), "docker.img") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			tt.setup(t, root)
			var proposed []string
			if tt.proposed != nil {
				proposed = tt.proposed(root)
			}
			// The runner files exist, as at the second admission of a start;
			// the context is elsewhere, so only the Dockerfile can conflict.
			for _, name := range []string{"app", "other"} {
				all := vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindWorkspace, StateDir: state(root, name), Docker: true, StateDisk: true, CacheDisk: true})
				writeBuildInputTree(t, []string{filepath.Join(state(root, name), "microvm")}, map[string]string{})
				for _, f := range all {
					writeBuildInputTree(t, nil, map[string]string{f: "x"})
				}
			}
			ws := &workspace.Resolved{Name: "app", Dockerfile: tt.input(root), BuildContext: t.TempDir()}
			err := checkVMAdmission(&config.Config{}, ws, nil, proposed, root)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("checkVMAdmission() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("checkVMAdmission() = nil, want the runner file refused as a build input")
			}
			assertContains(t, err.Error(), "lies in the read-write share")
		})
	}
}

// vmStateTree creates the state directory of workspace name under a fresh
// "workspaces" directory, and "microvm" in it when microvm is set. The guest
// data directory and the boot root stay missing, as before the first boot.
func vmStateTree(t *testing.T, root, name string, microvm bool) string {
	t.Helper()
	state := filepath.Join(root, "workspaces", name)
	dirs := []string{state, filepath.Join(state, "home")}
	if microvm {
		dirs = append(dirs, filepath.Join(state, "microvm"))
	}
	writeBuildInputTree(t, dirs, nil)
	return state
}

// TestCheckBuildInputsMissingVMRoots pins that a build input below the
// missing guest data directory or boot root of a VM counts as in it, whatever
// its spelling: the names of a missing path carry no identity to compare on
// a case-insensitive file system. Paths that exist beside them are fine. The
// cases do not depend on the case sensitivity of the file system.
func TestCheckBuildInputsMissingVMRoots(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "workspaces", "other")
	writeBuildInputTree(t, []string{other}, nil)
	file := func(p string) []buildInput { return []buildInput{{kind: inputDockerfile, path: p}} }
	ctx := func(p string) []buildInput { return []buildInput{{kind: inputContext, path: p, dir: true}} }

	tests := []struct {
		name    string
		microvm bool
		inputs  func(state string) []buildInput
		wantErr string
	}{
		{"Dockerfile in the missing guest directory", false, func(s string) []buildInput { return file(s + "/guest/Dockerfile") }, "lies in the read-write share"},
		{"Dockerfile in the missing guest directory spelled with other case", false, func(s string) []buildInput { return file(s + "/Guest/Dockerfile") }, "lies in the read-write share"},
		{"context equal to the missing guest directory spelled with other case", false, func(s string) []buildInput { return ctx(s + "/GUEST") }, "lies in the read-write share"},
		{"Dockerfile in the missing boot root and microvm", false, func(s string) []buildInput { return file(s + "/MicroVM/Rootfs-Work/Dockerfile") }, "lies in the read-write share"},
		{"Dockerfile in the missing boot root under microvm", true, func(s string) []buildInput { return file(s + "/microvm/ROOTFS-WORK/Dockerfile") }, "lies in the read-write share"},
		{"context equal to the missing boot root spelled with other case", true, func(s string) []buildInput { return ctx(s + "/MICROVM/rootfs-work") }, "lies in the read-write share"},
		{"Dockerfile beside the guest directory in the state directory", false, func(s string) []buildInput { return file(s + "/home/Dockerfile") }, ""},
		{"context equal to a state directory directory beside", false, func(s string) []buildInput { return ctx(s + "/home") }, ""},
		{"Dockerfile in the state directory of another workspace", false, func(string) []buildInput { return file(other + "/Dockerfile") }, ""},
		{"Dockerfile outside the state tree", false, func(string) []buildInput { return file(dir + "/Dockerfile") }, ""},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(dir, strconv.Itoa(i))
			state := vmStateTree(t, root, "app", tt.microvm)
			err := checkBuildInputs("app", tt.inputs(state), workspaceExports("app", state, nil, nil))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkBuildInputs() = nil, want %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

// TestCheckExportPathsMissingVMRoots pins that a read-write share below a
// missing guest data directory or boot root of another workspace counts as in
// it and can be moved by it, in either spelling, while two workspaces whose
// roots are all missing, a state directory included, do not conflict.
func TestCheckExportPathsMissingVMRoots(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	share := func(name, p string) []workspaceShare {
		return []workspaceShare{{workspace: name, share: vm.Share{HostPath: p}}}
	}

	t.Run("nested share is refused", func(t *testing.T) {
		t.Parallel()
		state := vmStateTree(t, filepath.Join(dir, "nested"), "app", true)
		for _, p := range []string{state + "/guest/proj", state + "/Guest/Proj", state + "/microvm/ROOTFS-WORK/proj"} {
			err := checkExportPaths(share("lib", p), workspaceExports("app", state, nil, nil))
			if err == nil {
				t.Fatalf("checkExportPaths(%q) = nil, want the share in the missing root refused", p)
			}
			assertContains(t, err.Error(), "can be moved by that workspace")
		}
	})
	t.Run("exact root and sibling are fine", func(t *testing.T) {
		t.Parallel()
		state := vmStateTree(t, filepath.Join(dir, "exact"), "app", false)
		for _, p := range []string{state + "/guest", state + "/home/proj", dir + "/exact/proj"} {
			if err := checkExportPaths(share("lib", p), workspaceExports("app", state, nil, nil)); err != nil {
				t.Errorf("checkExportPaths(%q) = %v, want nil", p, err)
			}
		}
	})
	// Each case owns its fixture: the second start has no state directory yet
	// in one, which another case must not have created.
	for _, tt := range []struct {
		name     string
		bStateOK bool
	}{{"concurrent starts with missing roots", true}, {"concurrent starts, second without state directory", false}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "-"))
			a := vmStateTree(t, root, "a", false)
			b := filepath.Join(root, "workspaces", "b")
			if tt.bStateOK {
				b = vmStateTree(t, root, "b", false)
			}
			ea, eb := workspaceExports("a", a, nil, nil), workspaceExports("b", b, nil, nil)
			if err := checkExportPaths(eb, ea); err != nil {
				t.Errorf("checkExportPaths(b, a) = %v, want nil", err)
			}
			if err := checkExportPaths(ea, eb); err != nil {
				t.Errorf("checkExportPaths(a, b) = %v, want nil", err)
			}
			inputs := []buildInput{{kind: inputContext, path: filepath.Join(root, "proj"), dir: true}}
			if err := checkBuildInputs("b", inputs, ea); err != nil {
				t.Errorf("checkBuildInputs(b, a) = %v, want nil", err)
			}
			if err := checkBuildInputs("a", inputs, eb); err != nil {
				t.Errorf("checkBuildInputs(a, b) = %v, want nil", err)
			}
		})
	}
}

// TestWritableRootBootRootReplaced pins that the boot root of a VM still
// matches after go-microvm removes "microvm" and recreates it, which also
// replaces the directory the root was sampled in or at: the root is located
// from the state directory by names and by the identity of what exists now,
// not by the identity sampled before. An existing directory beside the root
// is not taken for it.
func TestWritableRootBootRootReplaced(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		// sampled lists the directories of the VM when the roots are sampled.
		sampled []string
	}{
		{"microvm existed without the boot root", []string{"microvm"}},
		{"boot root existed", []string{"microvm", "microvm/rootfs-work"}},
		{"nothing of microvm existed", nil},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := vmStateTree(t, filepath.Join(dir, strconv.Itoa(i)), "app", false)
			for _, d := range tt.sampled {
				writeBuildInputTree(t, []string{filepath.Join(state, d)}, nil)
			}
			roots, err := writableRoots(workspaceExports("app", state, nil, nil))
			if err != nil {
				t.Fatal(err)
			}
			// What the boot does: microvm goes, microvm comes back, and the boot
			// root has not been filled yet.
			if err := os.RemoveAll(filepath.Join(state, "microvm")); err != nil {
				t.Fatal(err)
			}
			writeBuildInputTree(t, []string{filepath.Join(state, "microvm", "cache")}, nil)
			boot := vm.BootRootDir(state)
			for _, r := range roots {
				if r.export.share.HostPath != boot {
					continue
				}
				for _, p := range []string{
					boot + "/Dockerfile",
					state + "/MicroVM/Rootfs-Work/Dockerfile",
					state + "/microvm/Other/Dockerfile",
				} {
					if !r.holds(p) {
						t.Errorf("holds(%q) = false after the boot replaced microvm, want true", p)
					}
				}
				for _, p := range []string{
					state + "/home/Dockerfile",
					state + "/home/Missing/Dockerfile",
					state + "/microvm/cache/Dockerfile",
					state + "/microvm",
					state,
				} {
					if r.holds(p) {
						t.Errorf("holds(%q) = true, want false: not in the boot root", p)
					}
				}
				// The file system may recycle the inode of the removed root for the
				// sibling created since; a sample that matches the sibling must not
				// make it count, whether or not this run recycled one.
				sibling, err := os.Stat(filepath.Join(state, "microvm", "cache"))
				if err != nil {
					t.Fatal(err)
				}
				r.info = sibling
				for _, p := range []string{state + "/microvm/cache/Dockerfile", state + "/microvm/cache"} {
					if r.holds(p) {
						t.Errorf("holds(%q) = true with the sample of a sibling, want false: not in the boot root", p)
					}
				}
				return
			}
			t.Fatal("the boot root is not among the writable roots")
		})
	}
}

// TestCheckBuildInputsMissingBootRootCaseInsensitive pins that an input to
// the boot root below an existing "microvm" directory, spelled in other case,
// conflicts on a case-insensitive file system. It skips on a case-sensitive
// one.
func TestCheckBuildInputsMissingBootRootCaseInsensitive(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "workspaces", "app")
	writeBuildInputTree(t, []string{filepath.Join(state, "MicroVM")}, nil)
	physical, err := os.Stat(filepath.Join(state, "MicroVM"))
	if err != nil {
		t.Fatal(err)
	}
	probe, err := os.Stat(filepath.Join(state, "microvm"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		t.Skip("the temporary directory is on a case-sensitive filesystem")
	case err != nil:
		t.Fatal(err)
	case !os.SameFile(physical, probe):
		t.Skip("the temporary directory is on a filesystem that does not fold case")
	}
	inputs := []buildInput{{kind: inputDockerfile, path: filepath.Join(state, "MICROVM", "Rootfs-Work", "Dockerfile")}}
	err = checkBuildInputs("app", inputs, workspaceExports("app", state, nil, nil))
	if err == nil {
		t.Fatal("checkBuildInputs() = nil, want the boot root spelled in other case to count")
	}
	assertContains(t, err.Error(), "lies in the read-write share")
}

// TestCheckBuildInputsExactFile pins that an exact writable file exposes its
// own inode and nothing else: the file, its other hard links and the build
// contexts that hold either are conflicts, while its siblings, its directory
// and unrelated hard-linked files on the device are not. A directory share of
// the same directory keeps rejecting them.
func TestCheckBuildInputsExactFile(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(dir, "logs")
	exactPath := filepath.Join(logs, "runner.log")
	writeBuildInputTree(t, []string{logs, filepath.Join(dir, "alias"), filepath.Join(dir, "aliasctx"), filepath.Join(dir, "plain"), filepath.Join(dir, "trusted"), filepath.Join(dir, "other")}, map[string]string{
		exactPath:                                   "log\n",
		filepath.Join(logs, "Dockerfile"):           "FROM scratch\n",
		filepath.Join(dir, "plain", "Dockerfile"):   "FROM scratch\n",
		filepath.Join(dir, "trusted", "Dockerfile"): "FROM scratch\n",
		filepath.Join(dir, "other", "Dockerfile"):   "FROM scratch\n",
	})
	// Another name of the exact file's inode, in and outside a context, and
	// an unrelated linked file beside them.
	for from, to := range map[string]string{
		exactPath: filepath.Join(dir, "alias", "Dockerfile"),
		filepath.Join(dir, "other", "Dockerfile"):   filepath.Join(dir, "other", "Dockerfile.link"),
		filepath.Join(dir, "trusted", "Dockerfile"): filepath.Join(dir, "plain", "linked"),
	} {
		if err := os.Link(from, to); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(exactPath, filepath.Join(dir, "aliasctx", "runner.copy")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "trusted"), filepath.Join(logs, "link")); err != nil {
		t.Fatal(err)
	}
	exact := workspaceShare{workspace: "app", share: vm.Share{HostPath: exactPath}, exactFile: true}
	missing := workspaceShare{workspace: "app", share: vm.Share{HostPath: filepath.Join(dir, "plain", "later.log")}, exactFile: true}
	dirShare := workspaceShare{workspace: "app", share: vm.Share{HostPath: logs}}
	file := func(p string) buildInput { return buildInput{kind: inputDockerfile, path: p} }
	ctx := func(p string) buildInput { return buildInput{kind: inputContext, path: p, dir: true} }

	tests := []struct {
		name    string
		input   buildInput
		export  workspaceShare
		wantErr string
	}{
		{"Dockerfile is the exact file", file(exactPath), exact, "lies in the read-write share"},
		{"Dockerfile is another hard link of the exact file", file(filepath.Join(dir, "alias", "Dockerfile")), exact, "lies in the read-write share"},
		{"Dockerfile beside the exact file", file(filepath.Join(logs, "Dockerfile")), exact, ""},
		{"Dockerfile with unrelated hard links", file(filepath.Join(dir, "other", "Dockerfile")), exact, ""},
		{"Dockerfile of the exact file's directory share", file(filepath.Join(logs, "Dockerfile")), dirShare, "lies in the read-write share"},
		{"Dockerfile with unrelated hard links and a directory share", file(filepath.Join(dir, "other", "Dockerfile")), dirShare, "has other hard links"},
		{"context holds the exact file", ctx(logs), exact, "contains the read-write share"},
		{"context above the exact file", ctx(dir), exact, "contains the read-write share"},
		{"context holds another hard link of the exact file", ctx(filepath.Join(dir, "aliasctx")), exact, "has other hard links"},
		{"context with unrelated hard links", ctx(filepath.Join(dir, "plain")), exact, ""},
		{"context beside the exact file's directory", ctx(filepath.Join(dir, "trusted")), exact, ""},
		{"input runs through a link beside the exact file", file(filepath.Join(logs, "link", "Dockerfile")), exact, ""},
		{"input runs through a link inside the directory share", file(filepath.Join(logs, "link", "Dockerfile")), dirShare, "symbolic link"},
		{"missing exact file as the Dockerfile", file(missing.share.HostPath), missing, "lies in the read-write share"},
		{"sibling of the missing exact file", file(filepath.Join(dir, "plain", "Dockerfile")), missing, ""},
		{"context holding the missing exact file", ctx(filepath.Join(dir, "plain")), missing, "contains the read-write share"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkBuildInputs("app", []buildInput{tt.input}, []workspaceShare{tt.export})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkBuildInputs() = nil, want %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

// TestCheckBuildInputsExactFileInState pins the exact files below the state
// directory of a VM, which the runner or go-microvm creates later: the file
// and its spellings count while it is missing, even below a missing
// directory, and siblings and the directories around it do not. The cases do
// not depend on the case sensitivity of the file system.
func TestCheckBuildInputsExactFileInState(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		microvm bool // "microvm" exists in the state directory
		input   func(state string) buildInput
		wantErr bool
	}{
		{"the missing file", true, func(s string) buildInput { return inputFile(s + "/microvm/runner.log") }, true},
		{"the missing file in other case", true, func(s string) buildInput { return inputFile(s + "/microvm/Runner.LOG") }, true},
		{"the missing file with a non-ASCII spelling", true, func(s string) buildInput { return inputFile(s + "/microvm/runner.lo\u0261") }, true},
		{"the missing file below a missing directory", false, func(s string) buildInput { return inputFile(s + "/microvm/runner.log") }, true},
		{"the missing file below a missing directory in other case", false, func(s string) buildInput { return inputFile(s + "/MicroVM/runner.log") }, true},
		{"a missing sibling", true, func(s string) buildInput { return inputFile(s + "/microvm/other.txt") }, false},
		{"a missing sibling below a missing directory", false, func(s string) buildInput { return inputFile(s + "/microvm/other.txt") }, false},
		{"a file of the directory beside microvm", true, func(s string) buildInput { return inputFile(s + "/home/runner.log") }, false},
		{"the directory of the file", true, func(s string) buildInput { return buildInput{kind: inputContext, path: s + "/microvm", dir: true} }, true},
		{"the state directory as a context", true, func(s string) buildInput { return buildInput{kind: inputContext, path: s, dir: true} }, true},
		{"a Dockerfile in the directory of the file", true, func(s string) buildInput { return inputFile(s + "/microvm/Dockerfile") }, false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			state := vmStateTree(t, filepath.Join(dir, strconv.Itoa(i)), "app", tt.microvm)
			if tt.microvm {
				writeBuildInputTree(t, nil, map[string]string{filepath.Join(state, "microvm", "Dockerfile"): "FROM scratch\n"})
			}
			exports := []workspaceShare{{workspace: "app", share: vm.Share{HostPath: filepath.Join(state, "microvm", "runner.log")}, state: state, exactFile: true}}
			err := checkBuildInputs("app", []buildInput{tt.input(state)}, exports)
			switch {
			case tt.wantErr && err == nil:
				t.Fatal("checkBuildInputs() = nil, want a conflict")
			case !tt.wantErr && err != nil:
				t.Fatal(err)
			}
		})
	}
}

func inputFile(p string) buildInput { return buildInput{kind: inputDockerfile, path: p} }

// TestWritableRootExactFileReplaced pins that an exact file below the state
// directory is located by what exists now: after the boot replaces "microvm"
// and the runner creates the file again, the file counts, and a sample that
// matches a sibling, as a recycled inode would, does not make that sibling
// count.
func TestWritableRootExactFileReplaced(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := vmStateTree(t, dir, "app", true)
	logPath := filepath.Join(state, "microvm", "runner.log")
	writeBuildInputTree(t, nil, map[string]string{logPath: "old\n"})
	roots, err := writableRoots([]workspaceShare{{workspace: "app", share: vm.Share{HostPath: logPath}, state: state, exactFile: true}})
	if err != nil || len(roots) != 1 {
		t.Fatalf("writableRoots() = %d roots, %v; want 1", len(roots), err)
	}
	r := roots[0]
	if err := os.RemoveAll(filepath.Join(state, "microvm")); err != nil {
		t.Fatal(err)
	}
	writeBuildInputTree(t, []string{filepath.Join(state, "microvm")}, map[string]string{
		logPath: "new\n",
		filepath.Join(state, "microvm", "serial.log"): "other\n",
	})
	if !r.holds(logPath) {
		t.Errorf("holds(%q) = false after the file was replaced, want true", logPath)
	}
	sibling, err := os.Stat(filepath.Join(state, "microvm", "serial.log"))
	if err != nil {
		t.Fatal(err)
	}
	r.info = sibling
	for _, p := range []string{filepath.Join(state, "microvm", "serial.log"), filepath.Join(state, "microvm"), state} {
		if r.holds(p) {
			t.Errorf("holds(%q) = true with the sample of a sibling, want false: not the file", p)
		}
	}
}

// TestCheckExportPathsExactFile pins that an exact file does not make its
// directory writable for other workspaces' checks: a share nested beside the
// file is fine, while a file inside another workspace's directory share can be
// moved by that workspace.
func TestCheckExportPathsExactFile(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(dir, "logs")
	nested := filepath.Join(logs, "nested")
	writeBuildInputTree(t, []string{nested}, map[string]string{filepath.Join(logs, "runner.log"): "log\n"})
	exact := workspaceShare{workspace: "a", share: vm.Share{HostPath: filepath.Join(logs, "runner.log")}, exactFile: true}
	if err := checkExportPaths([]workspaceShare{{workspace: "b", share: vm.Share{HostPath: nested}}}, []workspaceShare{exact}); err != nil {
		t.Errorf("checkExportPaths(nested beside an exact file) = %v, want nil", err)
	}
	err = checkExportPaths([]workspaceShare{exact}, []workspaceShare{{workspace: "b", share: vm.Share{HostPath: logs}}})
	if err == nil {
		t.Fatal("checkExportPaths(exact file in another workspace's share) = nil, want a conflict")
	}
	assertContains(t, err.Error(), "can be moved by that workspace")
}

// fakeBuilderVM records an image builder VM in stateDir whose supervisor has
// pid.
func fakeBuilderVM(t *testing.T, stateDir string, pid int) {
	t.Helper()
	if err := vm.WriteSpec(vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", StateDir: stateDir}); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(vm.State{PID: pid, Ready: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(stateDir), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeStartingBuilder records a start of the builder in stateDir, which holds
// its start lock until the test ends and has reserved shares and writableFiles.
func fakeStartingBuilder(t *testing.T, stateDir, label string, shares []vm.Share, writableFiles []string) {
	t.Helper()
	lock, err := holdStartLock(stateDir, label)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := writeAdmission(stateDir, shares, writableFiles, nil); err != nil {
		t.Fatal(err)
	}
}

// realTempDir is a temporary directory without symbolic links in its path.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func liveNames(live []liveWorkspace) []string {
	names := make([]string, 0, len(live))
	for _, l := range live {
		names = append(names, l.name)
	}
	return names
}

// The builder shares its control directory, not its whole guest data
// directory; the rest is the boot root and the exact files of its runner.
func TestBuilderExports(t *testing.T) {
	t.Parallel()
	state := "/state/builder"
	files := vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindBuilder, StateDir: state})
	label := builderLabel("app")
	got := builderExports(label, state, nil, files)
	want := slices.Concat([]workspaceShare{
		{workspace: label, share: vm.Share{HostPath: vm.BuilderControlDir(state)}, state: state},
		{workspace: label, share: vm.Share{HostPath: vm.BootRootDir(state)}, state: state},
	}, exactFiles(label, state, files))
	if !slices.Equal(got, want) {
		t.Errorf("builderExports() = %+v, want %+v", got, want)
	}
	if len(files) != 2 {
		t.Errorf("RunnerWritableFiles(builder) = %v, want the Docker disk and the runner log", files)
	}
	for _, e := range got {
		if e.share.HostPath == vm.GuestDataDir(state) {
			t.Errorf("builderExports() exports the whole guest data directory: %+v", e)
		}
	}
}

func TestBuilderLabels(t *testing.T) {
	t.Parallel()
	labels := []string{builderLabel(""), builderLabel("app"), builderLabel("other")}
	for i, l := range labels {
		if !strings.Contains(l, " ") {
			t.Errorf("builderLabel() = %q, want a name with spaces, which no workspace name has", l)
		}
		if slices.Index(labels, l) != i {
			t.Errorf("builderLabel() = %q twice, want unique labels", l)
		}
	}
}

// Running, starting and orphaned builders are live in every state directory
// the VM root holds, the isolated builder of the excepted workspace among
// them; only the builder the caller names is left out.
func TestLiveVMsBuilders(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	ws := func(name string) string { return filepath.Join(root, "workspaces", name) }
	shared, appBuilder, otherBuilder := sharedBuilderDir(root), isolatedBuilderDir(ws("app")), isolatedBuilderDir(ws("other"))
	sharedLabel, appLabel, otherLabel := builderLabel(""), builderLabel("app"), builderLabel("other")

	fakeBuilderVM(t, shared, os.Getpid())
	// The isolated builder of the excepted workspace, being started.
	appFiles := vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindBuilder, StateDir: appBuilder})
	fakeStartingBuilder(t, appBuilder, appLabel, []vm.Share{{HostPath: "/b", GuestPath: "/b"}}, appFiles)
	// The supervisor of this one is gone, but its runner still serves it.
	fakeBuilderVM(t, otherBuilder, 0)
	fakeOrphanRunner(t, otherBuilder, os.Getpid())
	// A builder that ran once is not live.
	fakeBuilderVM(t, isolatedBuilderDir(ws("idle")), 0)
	fakeWorkspaceVM(t, root, "other", os.Getpid())

	got, err := liveVMs(root, "app", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{appLabel, "other", otherLabel, sharedLabel}; !slices.Equal(liveNames(got), want) {
		t.Fatalf("liveVMs() = %v, want %v", liveNames(got), want)
	}
	byName := map[string]liveWorkspace{}
	for _, l := range got {
		byName[l.name] = l
	}
	// A running builder exports what its spec says, a starting one what it
	// recorded.
	sharedFiles := vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindBuilder, StateDir: shared})
	if want := builderExports(sharedLabel, shared, nil, sharedFiles); !slices.Equal(byName[sharedLabel].exports, want) {
		t.Errorf("shared builder exports = %+v, want %+v", byName[sharedLabel].exports, want)
	}
	want := builderExports(appLabel, appBuilder, []vm.Share{{HostPath: "/b", GuestPath: "/b"}}, appFiles)
	if !slices.Equal(byName[appLabel].exports, want) {
		t.Errorf("starting builder exports = %+v, want %+v", byName[appLabel].exports, want)
	}
	if got := byName[otherLabel].exports; len(got) == 0 {
		t.Error("orphaned builder exports nothing, want its control directory, boot root and files")
	}

	// Leaving out one builder leaves out no other, and no workspace.
	got, err = liveVMs(root, "", appBuilder)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"other", otherLabel, sharedLabel}; !slices.Equal(liveNames(got), want) {
		t.Errorf("liveVMs(except builder) = %v, want %v", liveNames(got), want)
	}
	// liveWorkspaces has no builder to leave out.
	got, err = liveWorkspaces(root, "app")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{appLabel, "other", otherLabel, sharedLabel}; !slices.Equal(liveNames(got), want) {
		t.Errorf("liveWorkspaces() = %v, want %v", liveNames(got), want)
	}
}

// The shared builder lives beside the workspaces, so it counts without any
// workspace state.
func TestLiveVMsSharedBuilderOnly(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	fakeBuilderVM(t, sharedBuilderDir(root), os.Getpid())
	got, err := liveWorkspaces(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{builderLabel("")}; !slices.Equal(liveNames(got), want) {
		t.Errorf("liveWorkspaces() = %v, want %v", liveNames(got), want)
	}
	// A live builder without a spec could share anything.
	if err := os.Remove(vm.SpecFile(sharedBuilderDir(root))); err != nil {
		t.Fatal(err)
	}
	if _, err := liveWorkspaces(root, ""); err == nil {
		t.Error("liveWorkspaces() with a live builder without a spec = nil error")
	}
}

func TestCheckBuilderAdmission(t *testing.T) {
	t.Parallel()
	const label = "shared image builder VM"
	tests := []struct {
		name    string
		ws      func(root string) workspace.Resolved
		cfg     func(root string) *config.Config
		setup   func(t *testing.T, root string)
		wantErr []string
	}{
		{
			name: "inputs outside the exports",
			ws: func(root string) workspace.Resolved {
				return workspace.Resolved{Name: "app", Dockerfile: filepath.Join(root, "project", "Dockerfile")}
			},
		},
		{
			name: "own Dockerfile in the control directory",
			ws: func(root string) workspace.Resolved {
				return workspace.Resolved{Name: "app", Dockerfile: filepath.Join(vm.BuilderControlDir(sharedBuilderDir(root)), "Dockerfile")}
			},
			wantErr: []string{`of workspace "app" lies in the read-write share `, `of workspace "` + label + `"`, "mount them read-only"},
		},
		{
			name: "own build context holding the boot root",
			ws: func(root string) workspace.Resolved {
				return workspace.Resolved{Name: "app", Dockerfile: "https://example.com/Dockerfile", BuildContext: filepath.Join(sharedBuilderDir(root), "microvm")}
			},
			wantErr: []string{`build context `, `of workspace "app"`, `read-write share `, `of workspace "` + label + `"`},
		},
		{
			name: "own Dockerfile that is the Docker disk",
			ws: func(root string) workspace.Resolved {
				return workspace.Resolved{Name: "app", Dockerfile: filepath.Join(sharedBuilderDir(root), "docker.img")}
			},
			wantErr: []string{`of workspace "app" lies in the read-write share `},
		},
		{
			name: "own Dockerfile that is the runner log",
			ws: func(root string) workspace.Resolved {
				return workspace.Resolved{Name: "app", Dockerfile: vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindBuilder, StateDir: sharedBuilderDir(root)})[1]}
			},
			wantErr: []string{`of workspace "app" lies in the read-write share `},
		},
		{
			name: "configured workspace Dockerfile in the boot root",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			cfg: func(root string) *config.Config {
				return &config.Config{Workspaces: map[string]config.Workspace{"other": {Dockerfile: filepath.Join(vm.BootRootDir(sharedBuilderDir(root)), "Dockerfile")}}}
			},
			wantErr: []string{`Dockerfile `, `of workspace "other" lies in the read-write share `},
		},
		{
			name: "recorded inputs of a starting workspace of another configuration",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				in := buildInput{kind: inputDockerfile, path: filepath.Join(vm.BuilderControlDir(sharedBuilderDir(root)), "Dockerfile")}
				fakeStartingWorkspace(t, root, "foreign", nil, nil, []buildInput{in})
			},
			wantErr: []string{`of workspace "foreign" lies in the read-write share `},
		},
		{
			name: "inputs the caller reserved",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				in := buildInput{kind: inputDockerfile, path: filepath.Join(vm.BootRootDir(sharedBuilderDir(root)), "Dockerfile")}
				fakeStartingWorkspace(t, root, "app", nil, nil, []buildInput{in})
			},
			wantErr: []string{`of workspace "app" lies in the read-write share `},
		},
		{
			name: "read-write share of a running workspace holding the builder",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				fakeWorkspaceVM(t, root, "other", os.Getpid(), vm.Share{HostPath: root, GuestPath: "/r"})
			},
			wantErr: []string{`of workspace "` + label + `" lies in the read-write share `, `can be moved by that workspace`, sharePathRemedy},
		},
		{
			name: "read-write share of the starting caller holding the builder",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				fakeStartingWorkspace(t, root, "app", []vm.Share{{HostPath: root, GuestPath: "/r"}}, nil, nil)
			},
			wantErr: []string{`can be moved by that workspace`},
		},
		{
			name: "read-only share holding the builder",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				fakeWorkspaceVM(t, root, "other", os.Getpid(), vm.Share{HostPath: root, GuestPath: "/r", ReadOnly: true})
			},
		},
		{
			name: "other builder running",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				fakeBuilderVM(t, isolatedBuilderDir(filepath.Join(root, "workspaces", "other")), os.Getpid())
			},
		},
		{
			name: "earlier builder alive",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				fakeBuilderVM(t, sharedBuilderDir(root), os.Getpid())
			},
			wantErr: []string{label, "the earlier VM still runs"},
		},
		{
			name: "runner of an earlier builder alive without its supervisor",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				fakeBuilderVM(t, sharedBuilderDir(root), 0)
				fakeOrphanRunner(t, sharedBuilderDir(root), os.Getpid())
			},
			wantErr: []string{"the earlier VM still runs", "host process tools"},
		},
		{
			name: "earlier builder gone",
			ws:   func(string) workspace.Resolved { return workspace.Resolved{Name: "app"} },
			setup: func(t *testing.T, root string) {
				fakeBuilderVM(t, sharedBuilderDir(root), 0)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := realTempDir(t)
			// Missing directories below the builder could still become its
			// exports, so the inputs' own directories must exist.
			if err := os.MkdirAll(filepath.Join(root, "project"), 0o750); err != nil {
				t.Fatal(err)
			}
			if tt.setup != nil {
				tt.setup(t, root)
			}
			cfg := &config.Config{}
			if tt.cfg != nil {
				cfg = tt.cfg(root)
			}
			ws := tt.ws(root)
			dir := sharedBuilderDir(root)
			spec := vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", StateDir: dir}
			before := stateFiles(t, root)
			err := checkBuilderAdmission(cfg, &ws, spec, vm.RunnerWritableFiles(spec), label, root)
			if !maps.Equal(before, stateFiles(t, root)) {
				t.Error("checkBuilderAdmission() changed the records")
			}
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("checkBuilderAdmission() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkBuilderAdmission() = nil, want %q", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				assertContains(t, err.Error(), want)
			}
		})
	}
}

// The reservation holds the start lock, records the planned exports where
// concurrent admissions read them, and touches nothing when it refuses.
func TestReserveBuilder(t *testing.T) {
	t.Parallel()
	const label = "shared image builder VM"
	spec := func(root string) vm.Spec {
		return vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", StateDir: sharedBuilderDir(root)}
	}
	ws := &workspace.Resolved{Name: "app"}

	t.Run("recorded and visible while it starts", func(t *testing.T) {
		t.Parallel()
		root := realTempDir(t)
		s := spec(root)
		lock, err := reserveBuilder(&config.Config{}, ws, s, label, root)
		if err != nil {
			t.Fatal(err)
		}
		files := vm.RunnerWritableFiles(s)
		rec, err := readAdmission(s.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(rec.WritableFiles, files) || len(rec.Shares) != 0 || len(rec.Inputs) != 0 {
			t.Errorf("admission record = %+v, want the runner files %v only", rec, files)
		}
		if held, err := startLockHeld(s.StateDir); err != nil || !held {
			t.Errorf("startLockHeld() after the reservation = %v, %v; want true", held, err)
		}
		// Another start sees the builder through its lock and record.
		live, err := liveWorkspaces(root, "other")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{label}; !slices.Equal(liveNames(live), want) {
			t.Fatalf("liveWorkspaces() = %v, want %v", liveNames(live), want)
		}
		if want := builderExports(label, s.StateDir, nil, files); !slices.Equal(live[0].exports, want) {
			t.Errorf("exports of the starting builder = %+v, want %+v", live[0].exports, want)
		}
		if _, err := reserveBuilder(&config.Config{}, ws, s, label, root); err == nil {
			t.Error("second reserveBuilder() = nil error, want the builder refused while it starts")
		} else {
			assertContains(t, err.Error(), "being started by another jailoc process")
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if live, err := liveWorkspaces(root, "other"); err != nil || len(live) != 0 {
			t.Errorf("liveWorkspaces() after the start = %v, %v; want none", liveNames(live), err)
		}
	})

	refused := []struct {
		name  string
		setup func(t *testing.T, root string)
		cfg   *config.Config
		want  string
	}{
		{"earlier builder alive", func(t *testing.T, root string) { fakeBuilderVM(t, sharedBuilderDir(root), os.Getpid()) }, &config.Config{}, "the earlier VM still runs"},
		{"orphaned runner of an earlier builder", func(t *testing.T, root string) {
			fakeBuilderVM(t, sharedBuilderDir(root), 0)
			fakeOrphanRunner(t, sharedBuilderDir(root), os.Getpid())
		}, &config.Config{}, "the earlier VM still runs"},
		{"exposed input", func(t *testing.T, root string) {
			if err := os.MkdirAll(sharedBuilderDir(root), 0o700); err != nil {
				t.Fatal(err)
			}
		}, nil, "lies in the read-write share"},
	}
	for _, tt := range refused {
		t.Run("refused: "+tt.name, func(t *testing.T) {
			t.Parallel()
			root := realTempDir(t)
			tt.setup(t, root)
			s := spec(root)
			cfg := tt.cfg
			if cfg == nil {
				cfg = &config.Config{Workspaces: map[string]config.Workspace{"other": {Dockerfile: filepath.Join(vm.BuilderControlDir(s.StateDir), "Dockerfile")}}}
			}
			before := stateFiles(t, s.StateDir)
			lock, err := reserveBuilder(cfg, ws, s, label, root)
			if err == nil {
				_ = lock.Close()
				t.Fatal("reserveBuilder() = nil error, want the start refused")
			}
			assertContains(t, err.Error(), tt.want)
			if !maps.Equal(before, stateFiles(t, s.StateDir)) {
				t.Error("reserveBuilder() changed the records of the builder")
			}
			if held, err := startLockHeld(s.StateDir); err != nil || held {
				t.Errorf("startLockHeld() after a refused start = %v, %v; want the lock released", held, err)
			}
		})
	}

	// The start lock of the builder is the caller's own, so its scan leaves the
	// builder out: a record of an earlier generation, even an unreadable one,
	// is replaced and fails nothing. Another builder's is not.
	t.Run("own record excluded", func(t *testing.T) {
		t.Parallel()
		root := realTempDir(t)
		s := spec(root)
		if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.StateDir, admissionFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		lock, err := reserveBuilder(&config.Config{}, ws, s, label, root)
		if err != nil {
			t.Fatalf("reserveBuilder() = %v, want nil: the record of its own earlier generation is replaced", err)
		}
		defer func() { _ = lock.Close() }()
		if rec, err := readAdmission(s.StateDir); err != nil || len(rec.WritableFiles) == 0 {
			t.Errorf("admission record = %+v, %v; want the reservation", rec, err)
		}
	})

	t.Run("other builder record unreadable", func(t *testing.T) {
		t.Parallel()
		root := realTempDir(t)
		other := isolatedBuilderDir(filepath.Join(root, "workspaces", "other"))
		fakeStartingBuilder(t, other, builderLabel("other"), nil, nil)
		if err := os.WriteFile(filepath.Join(other, admissionFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		lock, err := reserveBuilder(&config.Config{}, ws, spec(root), label, root)
		if err == nil {
			_ = lock.Close()
			t.Fatal("reserveBuilder() = nil error, want the unreadable record of another builder to fail it")
		}
		assertContains(t, err.Error(), builderLabel("other"))
	})
}

// Whichever of the builder and the workspace starts first, the other start
// sees it: the builder's exports against the inputs and shares of the
// workspace, the isolated builder of the workspace itself included.
func TestCheckVMAdmissionBuilders(t *testing.T) {
	t.Parallel()
	base := realTempDir(t)
	root := filepath.Join(base, "state")
	app := filepath.Join(root, "workspaces", "app")
	project := filepath.Join(base, "project")
	inControl := func(dir string) *workspace.Resolved {
		return &workspace.Resolved{Name: "app", Dockerfile: filepath.Join(vm.BuilderControlDir(dir), "Dockerfile")}
	}
	elsewhere := &workspace.Resolved{Name: "app", Dockerfile: filepath.Join(project, "Dockerfile")}
	scratch := filepath.Join(base, "scratch")

	tests := []struct {
		name    string
		setup   func(t *testing.T, root string)
		ws      *workspace.Resolved
		shares  []vm.Share
		wantErr string
	}{
		{"nothing live", func(*testing.T, string) {}, elsewhere, []vm.Share{{HostPath: scratch, GuestPath: "/p"}}, ""},
		{"running shared builder exposes the Dockerfile", func(t *testing.T, r string) { fakeBuilderVM(t, sharedBuilderDir(r), os.Getpid()) }, inControl(sharedBuilderDir(root)), nil, `of workspace "` + builderLabel("") + `"`},
		{"starting isolated builder of the workspace exposes the Dockerfile", func(t *testing.T, r string) {
			fakeStartingBuilder(t, isolatedBuilderDir(filepath.Join(r, "workspaces", "app")), builderLabel("app"), nil, vm.RunnerWritableFiles(vm.Spec{Kind: vm.KindBuilder, StateDir: isolatedBuilderDir(filepath.Join(r, "workspaces", "app"))}))
		}, inControl(isolatedBuilderDir(app)), nil, `of workspace "` + builderLabel("app") + `"`},
		{"orphaned isolated builder of the workspace", func(t *testing.T, r string) {
			d := isolatedBuilderDir(filepath.Join(r, "workspaces", "app"))
			fakeBuilderVM(t, d, 0)
			fakeOrphanRunner(t, d, os.Getpid())
		}, &workspace.Resolved{Name: "app", Dockerfile: filepath.Join(vm.BootRootDir(isolatedBuilderDir(app)), "Dockerfile")}, nil, `of workspace "` + builderLabel("app") + `"`},
		{"share holding a running builder", func(t *testing.T, r string) { fakeBuilderVM(t, sharedBuilderDir(r), os.Getpid()) }, elsewhere, []vm.Share{{HostPath: root, GuestPath: "/r"}}, "can be moved by that workspace"},
		{"read-only share holding a running builder", func(t *testing.T, r string) { fakeBuilderVM(t, sharedBuilderDir(r), os.Getpid()) }, elsewhere, []vm.Share{{HostPath: root, GuestPath: "/r", ReadOnly: true}}, ""},
		{"running builder beside the inputs", func(t *testing.T, r string) { fakeBuilderVM(t, sharedBuilderDir(r), os.Getpid()) }, elsewhere, []vm.Share{{HostPath: scratch, GuestPath: "/p"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			b := realTempDir(t)
			r := filepath.Join(b, "state")
			tt.setup(t, r)
			ws := *tt.ws
			// The same paths, re-rooted at this test's own directory; the inputs
			// and shares lie beside the state root, as a read-write share must.
			ws.Dockerfile = strings.Replace(ws.Dockerfile, base, b, 1)
			shares := slices.Clone(tt.shares)
			for i := range shares {
				shares[i].HostPath = strings.Replace(shares[i].HostPath, base, b, 1)
			}
			for _, d := range []string{"project", "scratch"} {
				if err := os.MkdirAll(filepath.Join(b, d), 0o750); err != nil {
					t.Fatal(err)
				}
			}
			err := checkVMAdmission(&config.Config{}, &ws, shares, nil, r)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkVMAdmission() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkVMAdmission() = nil, want %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}
