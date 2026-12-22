package docker

import (
	"archive/tar"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/build"
	dockerclient "github.com/moby/moby/client"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/embed"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestBuildPresetImageEmptyContent(t *testing.T) {
	t.Parallel()
	for _, content := range [][]byte{nil, {}} {
		_, err := buildPresetImage(context.Background(), nil, content)
		if err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("buildPresetImage(%v) = %v, want empty content error", content, err)
		}
	}
}

func TestResolveBaseImageDockerfileLoadError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.Dockerfile")
	_, err := ResolveBaseImage(context.Background(), &config.Config{Base: config.BaseConfig{Dockerfile: path}}, "dev")
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("ResolveBaseImage = %v, want load error for %s", err, path)
	}
}

func TestBuildOverlayImageWithoutDockerfile(t *testing.T) {
	t.Parallel()
	base := "registry.example.com/base:v1"
	tag, err := BuildOverlayImage(context.Background(), base, workspace.Resolved{Name: "test"})
	if err != nil || tag != base {
		t.Fatalf("BuildOverlayImage = %q, %v, want %q", tag, err, base)
	}
}

func TestBuildOverlayImageInvalidBaseOrSource(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.Dockerfile")
	for _, tc := range []struct{ base, want string }{{"", "base image is empty"}, {"base:v1", path}} {
		_, err := BuildOverlayImage(context.Background(), tc.base, workspace.Resolved{Name: "test", Dockerfile: path})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("BuildOverlayImage(%q) = %v, want %q", tc.base, err, tc.want)
		}
	}
}

func TestInjectBaseArg(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ input, want string }{
		{"FROM ${BASE}\n", "ARG BASE\nFROM ${BASE}\n"},
		{"# syntax=docker/dockerfile:1\nFROM ${BASE}\n", "# syntax=docker/dockerfile:1\nARG BASE\nFROM ${BASE}\n"},
		{"# escape=`\n\nFROM ${BASE}\n", "# escape=`\n\nARG BASE\nFROM ${BASE}\n"},
	} {
		if got := string(injectBaseArg([]byte(tc.input))); got != tc.want {
			t.Errorf("injectBaseArg(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestProxyBuildArgs(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy:8080")
	got := proxyBuildArgs()
	if got["HTTP_PROXY"] == nil || *got["HTTP_PROXY"] != "http://proxy:8080" {
		t.Fatalf("HTTP_PROXY = %v", got["HTTP_PROXY"])
	}
	if err := os.Unsetenv("HTTP_PROXY"); err != nil {
		t.Fatal(err)
	}
	if _, exists := proxyBuildArgs()["HTTP_PROXY"]; exists {
		t.Fatal("unset HTTP_PROXY was forwarded")
	}
}

func TestSetUbuntuMirror(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ mirror, want string }{
		{"", DefaultUbuntuMirror},
		{"https://mirror.example.com/ubuntu", "https://mirror.example.com/ubuntu"},
	} {
		args := map[string]*string{}
		setUbuntuMirror(args, tt.mirror)
		if got := args[ubuntuMirrorArg]; got == nil || *got != tt.want {
			t.Errorf("setUbuntuMirror(%q) = %v, want %q", tt.mirror, got, tt.want)
		}
	}
}

// TestEmbeddedDockerfilesRewriteUbuntuMirror checks that the embedded
// Dockerfiles consume ubuntuMirrorArg before their first apt-get update.
func TestEmbeddedDockerfilesRewriteUbuntuMirror(t *testing.T) {
	t.Parallel()

	for name, content := range map[string][]byte{"Dockerfile": embed.Dockerfile(), "docker.Dockerfile": embed.DockerLayer()} {
		s := string(content)
		arg := strings.Index(s, "ARG "+ubuntuMirrorArg+"\n")
		rewrite := strings.Index(s, "/etc/apt/sources.list.d/ubuntu.sources")
		update := strings.Index(s, "apt-get update")
		if arg < 0 || rewrite < arg || update < rewrite {
			t.Errorf("%s: ARG %s at %d, sources rewrite at %d, apt-get update at %d; want them in this order", name, ubuntuMirrorArg, arg, rewrite, update)
		}
	}
}

func TestContentHash(t *testing.T) {
	t.Parallel()
	content := []byte("FROM ubuntu:24.04\n")
	h1 := contentHash(content, nil)
	h2 := contentHash(content, map[string]*string{})
	if h1 != h2 {
		t.Errorf("contentHash(nil) = %q != contentHash(empty) = %q", h1, h2)
	}
	v1 := "http://proxy1:8080"
	hWithProxy := contentHash(content, map[string]*string{"HTTP_PROXY": &v1})
	if hWithProxy == h1 {
		t.Errorf("contentHash with HTTP_PROXY matches hash without proxy")
	}
	v2 := "http://proxy2:8080"
	hWithProxy2 := contentHash(content, map[string]*string{"HTTP_PROXY": &v2})
	if hWithProxy2 == hWithProxy {
		t.Errorf("contentHash did not change when proxy value changed")
	}
	// Order of keys should not affect hash
	a, b := "foo", "bar"
	m1 := map[string]*string{"A": &a, "B": &b}
	m2 := map[string]*string{"B": &b, "A": &a}
	if contentHash(content, m1) != contentHash(content, m2) {
		t.Errorf("contentHash is not deterministic with respect to map iteration order")
	}
}

func TestLayersDockerfile(t *testing.T) {
	t.Parallel()

	claude, _ := agent.Lookup("claude")
	dockerStages := string(embed.DockerLayer()) + "\n"
	desktop := desktopInstall(embed.DesktopLayer(), embed.SelkiesClipboardPatch())
	npm := agentInstall(claude)
	const (
		from       = "FROM ${BASE}\n"
		clean      = "ARG JAILOC_CLEAN_CACHES\n"
		copyDocker = "COPY --from=docker /out/bin/ /usr/local/bin/\n" +
			"COPY --from=docker /out/cli-plugins/ /usr/local/lib/docker/cli-plugins/\n"
	)
	all := WorkspaceLayers{Docker: true, Desktop: true, Agent: &claude}
	tests := []struct {
		name string
		l    WorkspaceLayers
		user string
		want string
	}{
		{"docker", WorkspaceLayers{Docker: true}, "", layerHead + dockerStages + from + clean + nftablesInstall + copyDocker},
		{"desktop as root", WorkspaceLayers{Desktop: true}, "root", layerHead + from + clean + desktop},
		{"agent as 0:0", WorkspaceLayers{Agent: &claude}, "0:0", layerHead + from + clean + npm},
		{"desktop and chrome", WorkspaceLayers{Desktop: true, Chrome: "158.0.8127.88"}, "root", layerHead + from + clean + desktop + chromeInstall(embed.ChromeLayer(), "158.0.8127.88")},
		// The Docker files are copied last, so the docker stage downloads
		// them while the other steps run.
		{"all as agent", all, "agent", layerHead + dockerStages + from + "USER root\n" + clean + nftablesInstall + desktop + npm + copyDocker + "USER agent\n"},
		{"all as 1000:1000", all, "1000:1000", layerHead + dockerStages + from + "USER root\n" + clean + nftablesInstall + desktop + npm + copyDocker + "USER 1000:1000\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := string(layersDockerfile(tt.l, tt.user)); got != tt.want {
				t.Fatalf("layersDockerfile() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestWorkspaceLayersLabel(t *testing.T) {
	t.Parallel()

	h := &agent.Harness{Title: "Claude Code", Version: "2.0.0"}
	tests := []struct {
		l    WorkspaceLayers
		want string
	}{
		{WorkspaceLayers{Docker: true}, "Docker"},
		{WorkspaceLayers{Desktop: true, Agent: h}, "the desktop and Claude Code 2.0.0"},
		{WorkspaceLayers{Docker: true, Desktop: true, Agent: h}, "Docker, the desktop and Claude Code 2.0.0"},
		{WorkspaceLayers{Desktop: true, Chrome: "158.0.8127.88"}, "the desktop and Google Chrome 158.0.8127.88"},
	}
	for _, tt := range tests {
		if got := tt.l.label(); got != tt.want {
			t.Errorf("label() = %q, want %q", got, tt.want)
		}
	}
}

func TestDesktopInstall(t *testing.T) {
	t.Parallel()

	const patch = "RUN [\"python3\",\"-c\",\"print('patch')\"]\n"
	for _, fragment := range []string{"RUN apt-get update\n", "RUN apt-get update"} {
		if got, want := desktopInstall([]byte(fragment), "print('patch')"), "RUN apt-get update\n"+patch; got != want {
			t.Errorf("desktopInstall(%q) =\n%s\nwant\n%s", fragment, got, want)
		}
	}
}

func TestLayersDockerfileDesktopEmbedded(t *testing.T) {
	t.Parallel()

	got := string(layersDockerfile(WorkspaceLayers{Desktop: true}, "agent"))
	for _, want := range []string{"USER root\nARG " + cleanCachesArg + "\n", "xvfb", "selkies-2.2.1-${distro}-${arch}.deb", "Debian or Ubuntu"} {
		if !strings.Contains(got, want) {
			t.Errorf("desktop Dockerfile does not contain %q:\n%s", want, got)
		}
	}
	if !strings.HasSuffix(got, "\nUSER agent\n") {
		t.Errorf("desktop Dockerfile does not restore the user:\n%s", got)
	}
	// The classic builder drops the cache mounts and keeps a valid RUN.
	args := map[string]*string{}
	classic := string(forBuilder(build.BuilderV1, []byte(got), args))
	if strings.Contains(classic, "--mount=") {
		t.Errorf("classic desktop Dockerfile keeps cache mounts:\n%s", classic)
	}
	if v, ok := args[cleanCachesArg]; !ok || *v != "1" {
		t.Errorf("args[%s] = %v, %v, want 1", cleanCachesArg, v, ok)
	}
	if !strings.Contains(classic, "RUN if ") {
		t.Errorf("classic desktop Dockerfile RUN does not start with the apt check:\n%s", classic)
	}
	// The package is installed only after its checksum matched.
	verify := strings.Index(classic, `sha256sum -c -`)
	install := strings.Index(classic, `apt-get install -y --no-install-recommends "$tmp/selkies.deb"`)
	if verify < 0 || install < verify {
		t.Errorf("classic desktop Dockerfile installs the Selkies package before verifying it (sha256sum at %d, install at %d):\n%s", verify, install, classic)
	}
}

func TestChromeInstall(t *testing.T) {
	t.Parallel()

	const other = "157.0.8103.50"
	tests := []struct {
		name, version, amd64, arm64 string
	}{
		{"pinned version carries its checksums", config.DefaultChromeVersion, config.DefaultChromeSHA256["amd64"], config.DefaultChromeSHA256["arm64"]},
		{"other version has no checksums", other, "", ""},
	}
	for _, tt := range tests {
		for _, fragment := range []string{"RUN apt-get update\n", "RUN apt-get update"} {
			want := "ARG JAILOC_CHROME_VERSION=" + tt.version + "\nARG JAILOC_CHROME_SHA256_AMD64=" + tt.amd64 + "\nARG JAILOC_CHROME_SHA256_ARM64=" + tt.arm64 + "\nRUN apt-get update\n"
			if got := chromeInstall([]byte(fragment), tt.version); got != want {
				t.Errorf("%s: chromeInstall(%q) =\n%s\nwant\n%s", tt.name, fragment, got, want)
			}
		}
	}
	for arch, sum := range config.DefaultChromeSHA256 {
		if len(sum) != 64 || strings.Trim(sum, "0123456789abcdef") != "" {
			t.Errorf("DefaultChromeSHA256[%s] = %q, want a lowercase hex SHA256", arch, sum)
		}
	}
	if chromeInstall([]byte("RUN x\n"), config.DefaultChromeVersion) == chromeInstall([]byte("RUN x\n"), other) {
		t.Error("Dockerfiles of two Chrome versions are equal, so they would share a layer tag")
	}
}

func TestLayersDockerfileChromeEmbedded(t *testing.T) {
	t.Parallel()

	got := string(layersDockerfile(WorkspaceLayers{Desktop: true, Chrome: config.DefaultChromeVersion}, "agent"))
	for _, want := range []string{
		"\nARG " + chromeLayerArg + "=" + config.DefaultChromeVersion + "\n",
		"\nARG JAILOC_CHROME_SHA256_AMD64=" + config.DefaultChromeSHA256["amd64"] + "\n",
		"EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796",
		"google-chrome-stable=${ver}-1",
		"/pool/main/g/google-chrome-stable/google-chrome-stable_${ver}-1_${arch}.deb",
		"libnss3-tools",
		"repo_add_once=\"false\"",
		"is not the current stable version in Google's repository (${cur%-*}, ${arch}); set desktop.chrome_version",
		"/usr/local/bin/google-chrome",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Chrome Dockerfile does not contain %q:\n%s", want, got)
		}
	}
	if desktop, chrome := strings.Index(got, "selkies-2.2.1"), strings.Index(got, chromeLayerArg); desktop < 0 || chrome < desktop {
		t.Errorf("Chrome is installed before the desktop (desktop at %d, Chrome at %d)", desktop, chrome)
	}
	if !strings.HasSuffix(got, "\nUSER agent\n") {
		t.Errorf("Chrome Dockerfile does not restore the user:\n%s", got)
	}
	if strings.Contains(got, "--no-sandbox") {
		t.Error("Chrome Dockerfile must never disable the sandbox")
	}
	// The classic builder drops the cache mounts and keeps a valid RUN.
	args := map[string]*string{}
	classic := string(forBuilder(build.BuilderV1, []byte(got), args))
	if strings.Contains(classic, "--mount=") {
		t.Errorf("classic Chrome Dockerfile keeps cache mounts:\n%s", classic)
	}
	if !strings.Contains(classic, "RUN set -eu; ") {
		t.Errorf("classic Chrome Dockerfile RUN does not start with the shell options:\n%s", classic)
	}
	// The pinned package is installed only after its checksum matched. The
	// desktop step before it verifies Selkies the same way, so look at the
	// Chrome step only.
	_, classic, ok := strings.Cut(classic, "ARG "+chromeLayerArg)
	if !ok {
		t.Fatalf("classic Dockerfile has no %s", chromeLayerArg)
	}
	download := strings.Index(classic, `curl -fsSL -o "$deb"`)
	verify := strings.Index(classic, `| sha256sum -c -`)
	// A custom base may ship a newer Chrome, so the pinned one may downgrade it.
	local := strings.Index(classic, `apt-get install -y --allow-downgrades --no-install-recommends -o Dpkg::Options::=--force-confold "$deb" libnss3-tools`)
	if download < 0 || verify < download || local < verify {
		t.Errorf("pinned Chrome steps are out of order (download %d, verify %d, install %d):\n%s", download, verify, local, classic)
	}
	// Another version comes from the repository, trusted only once the key
	// fingerprint matched, and is installed only when it is the current one.
	fingerprint := strings.Index(classic, `!= "EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796"`)
	dearmor := strings.Index(classic, "--dearmor")
	madison := strings.Index(classic, "apt-cache madison google-chrome-stable")
	install := strings.Index(classic, `apt-get install -y --allow-downgrades --no-install-recommends -o Dpkg::Options::=--force-confold "google-chrome-stable=`)
	if fingerprint < local || dearmor < fingerprint || madison < dearmor || install < madison {
		t.Errorf("repository Chrome steps are out of order (fingerprint %d, dearmor %d, madison %d, install %d):\n%s", fingerprint, dearmor, madison, install, classic)
	}
}

func TestBuildWorkspaceLayersRejectsInvalidChromeVersion(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"stable", "158.0.8127", "158.0.8127.88-1", "158.0.8127.88\nRUN id"} {
		if _, err := BuildWorkspaceLayers(context.Background(), "base", WorkspaceLayers{Desktop: true, Chrome: version}); err == nil || !strings.Contains(err.Error(), "invalid Chrome version") {
			t.Errorf("BuildWorkspaceLayers(Chrome %q) error = %v, want an invalid version error", version, err)
		}
	}
}

func TestAgentInstall(t *testing.T) {
	t.Parallel()

	claude, _ := agent.Lookup("claude")
	want := "RUN --mount=type=cache,target=/root/.npm npm install -g --cache /root/.npm --allow-scripts='@anthropic-ai/claude-code' '@anthropic-ai/claude-code@" + claude.Version + "' \\\n" +
		"    && if [ -n \"$JAILOC_CLEAN_CACHES\" ]; then rm -rf /root/.npm; fi\n"
	if got := agentInstall(claude); got != want {
		t.Fatalf("agentInstall() =\n%s\nwant\n%s", got, want)
	}
}

func TestAgentInstallRelease(t *testing.T) {
	t.Parallel()

	h := agent.Harness{
		Binary:  "cli",
		Version: "2.0.0",
		Release: &agent.Release{
			Repo:    "owner/cli",
			Asset:   "cli_linux_{arch}.tar.gz",
			Binary:  "native",
			Version: "2.0.0",
			SHA256:  map[string]string{"x64": "aaa", "arm64": "bbb"},
		},
	}
	want := "RUN set -eu; \\\n" +
		"    case \"$(uname -m)\" in \\\n" +
		"      x86_64) arch=x64 sha=aaa ;; \\\n" +
		"      aarch64) arch=arm64 sha=bbb ;; \\\n" +
		"      *) echo \"unsupported architecture $(uname -m)\" >&2; exit 1 ;; \\\n" +
		"    esac; \\\n" +
		"    tmp=$(mktemp -d); \\\n" +
		"    curl -fsSL -o \"$tmp/release.tar.gz\" \"https://github.com/owner/cli/releases/download/2.0.0/cli_linux_${arch}.tar.gz\"; \\\n" +
		"    echo \"${sha}  $tmp/release.tar.gz\" | sha256sum -c -; \\\n" +
		"    tar -xzf \"$tmp/release.tar.gz\" -C \"$tmp\" 'native'; \\\n" +
		"    install -m 0755 \"$tmp/native\" '/usr/local/bin/cli'; \\\n" +
		"    rm -rf \"$tmp\"\n"
	if got := agentInstall(h); got != want {
		t.Fatalf("agentInstall() =\n%s\nwant\n%s", got, want)
	}
}

func TestAgentInstallPyPI(t *testing.T) {
	t.Parallel()

	h := agent.Harness{
		Binary:  "cli",
		Version: "2.0.0",
		PyPI:    &agent.PyPI{Package: "pkg", Python: "3.14", Version: "2.0.0", Uploaded: "2026-01-02T03:04:05Z"},
	}
	install := " set -eu; \\\n" + pypiInstallHead("cli") +
		"    \"$tmp/uv\" tool install --python '3.14' --compile-bytecode --exclude-newer '2026-01-02T03:04:05Z' 'pkg==2.0.0'; \\\n" +
		"    rm -rf \"$tmp\"; \\\n" +
		"    if [ -n \"${JAILOC_CLEAN_CACHES:-}\" ]; then rm -rf /root/.cache/uv; fi\n"
	got := agentInstall(h)
	if want := "RUN --mount=type=cache,target=/root/.cache/uv" + install; got != want {
		t.Fatalf("agentInstall() =\n%s\nwant\n%s", got, want)
	}
	classic := string(forBuilder(build.BuilderV1, []byte(got), map[string]*string{}))
	if want := "RUN" + install; classic != want {
		t.Fatalf("agentInstall() for the classic builder =\n%s\nwant\n%s", classic, want)
	}
}

func TestAgentInstallPyPIExtrasAndSetup(t *testing.T) {
	t.Parallel()

	h := agent.Harness{
		Binary:  "cli",
		Version: "1.2.3",
		PyPI:    &agent.PyPI{Package: "cli-ai", Extras: []string{"a", "b"}, Python: "3.12", Setup: "\"$python\" -m setup", Version: "1.2.3", Uploaded: "2026-01-02T03:04:05Z"},
	}
	want := "RUN --mount=type=cache,target=/root/.cache/uv set -eu; \\\n" + pypiInstallHead("cli") +
		"    \"$tmp/uv\" tool install --python '3.12' --compile-bytecode --exclude-newer '2026-01-02T03:04:05Z' 'cli-ai[a,b]==1.2.3'; \\\n" +
		"    python='/opt/cli/tools/cli-ai/bin/python'; \\\n" +
		"    \"$python\" -m setup; \\\n" +
		"    rm -rf \"$tmp\"; \\\n" +
		"    if [ -n \"${JAILOC_CLEAN_CACHES:-}\" ]; then rm -rf /root/.cache/uv; fi\n"
	if got := agentInstall(h); got != want {
		t.Fatalf("agentInstall() =\n%s\nwant\n%s", got, want)
	}
}

// pypiInstallHead is the part of the PyPI install instructions of the binary
// that is the same for every package: the uv download and its environment.
func pypiInstallHead(binary string) string {
	return "    case \"$(uname -m)\" in \\\n" +
		"      x86_64) triple=x86_64-unknown-linux-musl sha=" + uvSHA256["x86_64-unknown-linux-musl"] + " ;; \\\n" +
		"      aarch64) triple=aarch64-unknown-linux-musl sha=" + uvSHA256["aarch64-unknown-linux-musl"] + " ;; \\\n" +
		"      *) echo \"unsupported architecture $(uname -m)\" >&2; exit 1 ;; \\\n" +
		"    esac; \\\n" +
		"    tmp=$(mktemp -d); \\\n" +
		"    curl -fsSL -o \"$tmp/uv.tar.gz\" \"https://github.com/astral-sh/uv/releases/download/" + uvVersion + "/uv-${triple}.tar.gz\"; \\\n" +
		"    echo \"${sha}  $tmp/uv.tar.gz\" | sha256sum -c -; \\\n" +
		"    tar -xzf \"$tmp/uv.tar.gz\" -C \"$tmp\" --strip-components=1; \\\n" +
		"    export UV_NO_CONFIG=1 UV_CACHE_DIR=/root/.cache/uv UV_LINK_MODE=copy UV_PYTHON_PREFERENCE=only-managed \\\n" +
		"      UV_PYTHON_INSTALL_DIR='/opt/" + binary + "/python' UV_TOOL_DIR='/opt/" + binary + "/tools' UV_TOOL_BIN_DIR=/usr/local/bin; \\\n"
}

func TestForBuilder(t *testing.T) {
	t.Parallel()

	dockerfile := "FROM x\n" +
		"RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \\\n" +
		"    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \\\n" +
		"    apt-get update\n" +
		"RUN --mount=type=cache,target=/root/.npm npm install -g x \\\n" +
		"    && true\n" +
		"RUN --mount=type=secret,id=s cat /run/secrets/s\n"
	tests := []struct {
		name      string
		version   build.BuilderVersion
		want      string
		wantClean bool
	}{
		{"buildkit", build.BuilderBuildKit, dockerfile, false},
		{"classic", build.BuilderV1, "FROM x\n" +
			"RUN apt-get update\n" +
			"RUN npm install -g x \\\n" +
			"    && true\n" +
			"RUN --mount=type=secret,id=s cat /run/secrets/s\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := map[string]*string{}
			if got := string(forBuilder(tt.version, []byte(dockerfile), args)); got != tt.want {
				t.Fatalf("forBuilder() =\n%s\nwant\n%s", got, tt.want)
			}
			if v, ok := args[cleanCachesArg]; ok != tt.wantClean || (ok && *v != "1") {
				t.Fatalf("args[%s] = %v, %v, want set %v", cleanCachesArg, v, ok, tt.wantClean)
			}
		})
	}
}

// fakeImage is an image of a fakeEngine.
type fakeImage struct {
	user    string
	env     []string
	onBuild []string
	// nonDebian images have no /etc/debian_version.
	nonDebian bool
}

// fakeEngine is a fake Docker daemon that knows a fixed set of images, fails
// every pull and reports BuildKit as its builder when buildKit is set.
type fakeEngine struct {
	buildKit bool
	images   map[string]fakeImage

	mu         sync.Mutex
	requests   []string
	containers map[string]string // container ID -> image reference
	// removals records, per DELETE /containers/{id}, whether it asked for the
	// container's anonymous volumes to be removed too (v=1).
	removals []bool
}

func (e *fakeEngine) handler(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.requests = append(e.requests, r.Method+" "+r.URL.Path)
	e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	if strings.HasPrefix(path, "/v1.") {
		path = path[strings.Index(path[1:], "/")+1:]
	}
	switch {
	case path == "/_ping":
		w.Header().Set("API-Version", "1.52")
		w.Header().Set("OSType", "linux")
		if e.buildKit {
			w.Header().Set("Builder-Version", "2")
		}
		_, _ = w.Write([]byte("OK"))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		ref := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
		img, ok := e.images[ref]
		if !ok {
			http.Error(w, `{"message":"No such image: `+ref+`"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":           hexID("a"),
			"Os":           "linux",
			"Architecture": runtime.GOARCH,
			"Config":       map[string]any{"User": img.user, "Env": img.env, "OnBuild": img.onBuild},
		})
	case r.Method == http.MethodPost && path == "/containers/create":
		e.createContainer(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/archive"):
		e.containerArchive(w, strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/archive"))
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
		e.mu.Lock()
		e.removals = append(e.removals, r.URL.Query().Get("v") == "1")
		e.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && path == "/images/create":
		http.Error(w, `{"message":"pull access denied, repository does not exist"}`, http.StatusInternalServerError)
	default:
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	}
}

// createContainer creates a fake container of a known image. Its ID is
// "fake-container-" plus the image reference, with path separators replaced.
func (e *fakeEngine) createContainer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Image string
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"message":"bad request"}`, http.StatusBadRequest)
		return
	}
	if _, ok := e.images[body.Image]; !ok {
		http.Error(w, `{"message":"No such image: `+body.Image+`"}`, http.StatusNotFound)
		return
	}
	id := "fake-container-" + strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(body.Image)
	e.mu.Lock()
	if e.containers == nil {
		e.containers = make(map[string]string)
	}
	e.containers[id] = body.Image
	e.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Warnings": []string{}})
}

// containerArchive serves /etc/debian_version of a fake container, which
// non-Debian images lack.
func (e *fakeEngine) containerArchive(w http.ResponseWriter, id string) {
	e.mu.Lock()
	ref, ok := e.containers[id]
	e.mu.Unlock()
	if !ok {
		http.Error(w, `{"message":"No such container: `+id+`"}`, http.StatusNotFound)
		return
	}
	if e.images[ref].nonDebian {
		http.Error(w, `{"message":"Could not find the file /etc/debian_version in container `+id+`"}`, http.StatusNotFound)
		return
	}
	const content = "12.0\n"
	stat, _ := json.Marshal(map[string]any{"name": "debian_version", "size": len(content), "mode": 0o644, "mtime": "2024-01-01T00:00:00Z", "linkTarget": ""})
	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
	w.Header().Set("Content-Type", "application/x-tar")
	tw := tar.NewWriter(w)
	_ = tw.WriteHeader(&tar.Header{Name: "debian_version", Mode: 0o644, Size: int64(len(content))})
	_, _ = tw.Write([]byte(content))
	_ = tw.Close()
}

// start serves e and returns its address as a Docker host.
func (e *fakeEngine) start(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(e.handler))
	t.Cleanup(ts.Close)
	return "tcp://" + strings.TrimPrefix(ts.URL, "http://")
}

func (e *fakeEngine) client(t *testing.T) *dockerclient.Client {
	t.Helper()
	cli, err := dockerclient.New(dockerclient.WithHost(e.start(t)), dockerclient.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

// requested returns the requests that start with prefix, as "METHOD path".
func (e *fakeEngine) requested(prefix string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, r := range e.requests {
		if strings.Contains(r, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func testBuildCA(t *testing.T) *BuildCA {
	t.Helper()
	ca, err := NewBuildCA([]byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"))
	if err != nil || ca == nil {
		t.Fatalf("NewBuildCA = %v, %v", ca, err)
	}
	return ca
}

// TestEnsureImage points the Docker environment at a fake daemon, so it does
// not run in parallel.
func TestEnsureImage(t *testing.T) {
	e := &fakeEngine{}
	t.Setenv("DOCKER_HOST", e.start(t))
	t.Setenv("DOCKER_API_VERSION", "1.52")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")

	const ref = "registry.example.com/base:v1"
	misleading := []string{"builder VM", "ca_bundle", "host Docker daemon"}

	t.Run("a pull failure is the tagged pull error", func(t *testing.T) {
		err := EnsureImage(context.Background(), ref)
		if err == nil {
			t.Fatal("EnsureImage = nil, want error")
		}
		if !errors.Is(err, ErrImagePull) {
			t.Errorf("error %q is not ErrImagePull", err)
		}
		for _, want := range []string{"pull image " + ref, "pull access denied"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
		for _, bad := range misleading {
			if strings.Contains(err.Error(), bad) {
				t.Errorf("error %q has %q guidance", err, bad)
			}
		}
	})

	t.Run("a CA build base pull failure keeps the registry error without CA advice", func(t *testing.T) {
		_, err := prepareCADockerfile(context.Background(), e.client(t), []byte("FROM "+ref+"\n"), nil, testBuildCA(t))
		if err == nil {
			t.Fatal("prepareCADockerfile = nil, want error")
		}
		if !errors.Is(err, ErrImagePull) {
			t.Errorf("error %q is not ErrImagePull", err)
		}
		for _, want := range []string{"prepare image " + ref + " for ca_bundle trust", "pull image " + ref, "pull access denied"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
		for _, bad := range []string{"builder VM", "ca_bundle = false", "host Docker daemon"} {
			if strings.Contains(err.Error(), bad) {
				t.Errorf("error %q has %q guidance", err, bad)
			}
		}
	})
}

func TestBuildImagesRejectClassicBuilderWithCA(t *testing.T) {
	t.Parallel()
	ca := testBuildCA(t)
	ctx := context.Background()

	t.Run("embedded", func(t *testing.T) {
		t.Parallel()
		e := &fakeEngine{}
		err := buildEmbeddedImage(ctx, e.client(t), "jailoc-base:embedded"+ca.tagSuffix(), "", ca)
		if err == nil || !strings.Contains(err.Error(), "requires BuildKit") {
			t.Fatalf("buildEmbeddedImage = %v, want the BuildKit error", err)
		}
		if got := e.requested("/images/"); len(got) != 0 {
			t.Errorf("rejected build still touched images: %v", got)
		}
	})

	t.Run("preset", func(t *testing.T) {
		t.Parallel()
		e := &fakeEngine{}
		_, err := buildPresetImage(ctx, e.client(t), []byte("FROM ubuntu:26.04\n"), ca)
		if err == nil || !strings.Contains(err.Error(), "requires BuildKit") {
			t.Fatalf("buildPresetImage = %v, want the BuildKit error", err)
		}
		if got := e.requested("/images/"); len(got) != 0 {
			t.Errorf("rejected build still touched images: %v", got)
		}
	})
}

func TestOptionalBuildCAVariadicEntryPoints(t *testing.T) {
	t.Parallel()
	ca := testBuildCA(t)
	ctx := context.Background()
	if _, err := ResolveBaseImage(ctx, nil, "dev", ca, ca); err == nil || !strings.Contains(err.Error(), "at most one") {
		t.Errorf("ResolveBaseImage with two CAs = %v, want error", err)
	}
	ws := workspace.Resolved{Name: "x", Dockerfile: "/nonexistent/Dockerfile"}
	if _, err := BuildOverlayImage(ctx, "base", ws, ca, ca); err == nil || !strings.Contains(err.Error(), "at most one") {
		t.Errorf("BuildOverlayImage with two CAs = %v, want error", err)
	}
	if _, err := BuildWorkspaceLayers(ctx, "base", WorkspaceLayers{Docker: true}, ca, ca); err == nil || !strings.Contains(err.Error(), "at most one") {
		t.Errorf("BuildWorkspaceLayers with two CAs = %v, want error", err)
	}
}

func TestOverlayBuildContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, content := range map[string]string{"app.txt": "app\n", "sub/lib.txt": "lib\n"} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dockerfile := []byte("ARG BASE\nFROM ${BASE}\nCOPY app.txt /\n")
	stream, name, err := overlayBuildContext(dir, dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !strings.HasPrefix(name, "jailoc-overlay-") || !strings.HasSuffix(name, ".Dockerfile") || strings.Contains(name, "/") {
		t.Errorf("overlayBuildContext() Dockerfile name = %q, want jailoc-overlay-*.Dockerfile at the context root", name)
	}
	files := map[string]string{}
	tr := tar.NewReader(stream)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[hdr.Name] = string(data)
	}
	want := map[string]string{"app.txt": "app\n", "sub/lib.txt": "lib\n", name: string(dockerfile)}
	for n, content := range want {
		if got, ok := files[n]; !ok || got != content {
			t.Errorf("context entry %q = %q (present %v), want %q", n, got, ok, content)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("context directory has %d entries after the build context was made, want 2: the Dockerfile must not be written into it", len(entries))
	}
}

func TestOverlayBuildContextRejectsMissingOrFileContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []string{filepath.Join(dir, "missing"), file} {
		if stream, _, err := overlayBuildContext(ctx, []byte("FROM scratch\n")); err == nil {
			_ = stream.Close()
			t.Errorf("overlayBuildContext(%q) = nil error, want a build context that is not a directory rejected", ctx)
		}
	}
}
