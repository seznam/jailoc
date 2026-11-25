package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fatih/color"
	archive "github.com/moby/go-archive"
	dockerclient "github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/jsonmessage"
	"github.com/moby/term"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/embed"
	"github.com/seznam/jailoc/internal/workspace"
)

func displayStream(r io.Reader) error {
	fd, isTerminal := term.GetFdInfo(os.Stderr)
	return jsonmessage.DisplayJSONMessagesStream(r, os.Stderr, fd, isTerminal, nil)
}

// ResolveBaseImage builds the base image of cfg and returns its tag. The
// optional trailing ca is the CA bundle forwarded into the build; see
// optionalBuildCA.
func ResolveBaseImage(ctx context.Context, cfg *config.Config, version string, cas ...*BuildCA) (string, error) {
	ca, err := optionalBuildCA(cas)
	if err != nil {
		return "", fmt.Errorf("resolve base image: %w", err)
	}
	slog.Debug("resolving base image", "version", version)

	if cfg != nil && strings.TrimSpace(cfg.Base.Dockerfile) != "" {
		source := strings.TrimSpace(cfg.Base.Dockerfile)
		_, _ = color.New(color.FgCyan).Printf("Loading preset Dockerfile from %s...\n", source)
		content, err := loadDockerfile(ctx, source, ca)
		if err != nil {
			return "", fmt.Errorf("load dockerfile from %q: %w", source, err)
		}

		engineCli, err := dockerclient.New(dockerclient.FromEnv)
		if err != nil {
			return "", fmt.Errorf("create Docker Engine client for preset build: %w", err)
		}
		defer func() { _ = engineCli.Close() }()

		_, _ = color.New(color.FgCyan).Printf("Building preset base image...\n")
		tag, err := buildPresetImage(ctx, engineCli, content, ca)
		if err != nil {
			return "", fmt.Errorf("build preset image: %w", err)
		}

		slog.Debug("base image resolved", "tag", tag)
		return tag, nil
	}

	embeddedTag := "jailoc-base:embedded" + ca.tagSuffix()
	engineCli, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		return "", fmt.Errorf("create Docker Engine client for embedded build: %w", err)
	}
	defer func() { _ = engineCli.Close() }()

	mirror := ""
	if cfg != nil {
		mirror = cfg.Base.UbuntuMirror
	}
	if err := buildEmbeddedImage(ctx, engineCli, embeddedTag, mirror, ca); err != nil {
		return "", fmt.Errorf("build embedded base image: %w", err)
	}

	slog.Debug("base image resolved", "tag", embeddedTag)
	return embeddedTag, nil
}

// proxyBuildArgs returns Docker build args for proxy environment variables
// set in the current process environment. Docker Engine API (unlike Docker CLI)
// does not forward these automatically — they must be passed explicitly.
func proxyBuildArgs() map[string]*string {
	keys := []string{
		"HTTP_PROXY", "http_proxy",
		"HTTPS_PROXY", "https_proxy",
		"NO_PROXY", "no_proxy",
		"FTP_PROXY", "ftp_proxy",
		"ALL_PROXY", "all_proxy",
	}

	args := make(map[string]*string)
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			args[k] = &v
		}
	}

	return args
}

// ubuntuMirrorArg is the build argument of the embedded Dockerfiles that
// names the Ubuntu archive their apt sources point to.
const ubuntuMirrorArg = "UBUNTU_MIRROR"

// DefaultUbuntuMirror is the Ubuntu archive of the embedded images when
// [base] ubuntu_mirror is unset. archive.ubuntu.com, which serves arm64 since
// Ubuntu 26.04, often answers slowly or with errors, and apt waits on it.
const DefaultUbuntuMirror = "http://cz.archive.ubuntu.com/ubuntu"

// setUbuntuMirror sets ubuntuMirrorArg in args to mirror, or to
// DefaultUbuntuMirror when mirror is empty.
func setUbuntuMirror(args map[string]*string, mirror string) {
	if mirror == "" {
		mirror = DefaultUbuntuMirror
	}
	args[ubuntuMirrorArg] = &mirror
}

func buildEmbeddedImage(ctx context.Context, cli dockerclient.APIClient, tag, mirror string, cas ...*BuildCA) error {
	ca, err := optionalBuildCA(cas)
	if err != nil {
		return fmt.Errorf("build embedded image: %w", err)
	}
	if err := ca.ValidateSecretSize(); err != nil {
		return fmt.Errorf("build embedded image: %w", err)
	}
	tmpDir, err := os.MkdirTemp("", "jailoc-embedded-dockerfile-")
	if err != nil {
		return fmt.Errorf("create temp directory for embedded Dockerfile: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	buildContextDir := tmpDir
	slog.Debug("building image", "tag", tag, "context", buildContextDir)

	version, err := builderVersion(ctx, cli)
	if err != nil {
		return err
	}
	if err := requireBuildKit(version, ca); err != nil {
		return err
	}
	buildArgs := proxyBuildArgs()
	setUbuntuMirror(buildArgs, mirror)
	content := forBuilder(version, embed.Dockerfile(), buildArgs)
	hash := contentHash(content, ca.hashArgs(buildArgs))
	if haveImage(ctx, cli, tag, hash) {
		slog.Info("image up to date", "image", tag)
		return nil
	}
	content, err = prepareCADockerfile(ctx, cli, content, buildArgs, ca)
	if err != nil {
		return fmt.Errorf("prepare embedded Dockerfile: %w", err)
	}
	dockerfilePath := filepath.Join(tmpDir, "Dockerfile")
	if err := os.WriteFile(dockerfilePath, content, 0o600); err != nil {
		return fmt.Errorf("write embedded Dockerfile to %q: %w", dockerfilePath, err)
	}

	_, _ = color.New(color.FgCyan).Printf("Building embedded base image...\n")
	labels := buildLabels()
	labels[ContentLabel] = hash
	buildCtx, err := archive.TarWithOptions(tmpDir, &archive.TarOptions{})
	if err != nil {
		return fmt.Errorf("create build context tar for %q: %w", tmpDir, err)
	}
	defer func() { _ = buildCtx.Close() }()

	err = imageBuild(ctx, cli, buildCtx, version, dockerclient.ImageBuildOptions{
		Tags:      []string{tag},
		BuildArgs: buildArgs,
		Labels:    labels,
		Remove:    true,
	}, ca)
	if err != nil {
		return fmt.Errorf("build embedded image in %q: %w", tmpDir, err)
	}

	return nil
}

func buildPresetImage(ctx context.Context, cli dockerclient.APIClient, dockerfileContent []byte, cas ...*BuildCA) (string, error) {
	if len(dockerfileContent) == 0 {
		return "", fmt.Errorf("dockerfile content is empty")
	}
	ca, err := optionalBuildCA(cas)
	if err != nil {
		return "", fmt.Errorf("build preset image: %w", err)
	}
	if err := ca.ValidateSecretSize(); err != nil {
		return "", fmt.Errorf("build preset image: %w", err)
	}

	version, err := builderVersion(ctx, cli)
	if err != nil {
		return "", err
	}
	if err := requireBuildKit(version, ca); err != nil {
		return "", err
	}
	buildArgs := proxyBuildArgs()

	hash := sha256.Sum256(dockerfileContent)
	presetTag := fmt.Sprintf("jailoc-base:preset-%x%s", hash[:8], ca.tagSuffix())

	dockerfileContent, err = prepareCADockerfile(ctx, cli, dockerfileContent, buildArgs, ca)
	if err != nil {
		return "", fmt.Errorf("prepare preset Dockerfile: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "jailoc-preset-dockerfile-")
	if err != nil {
		return "", fmt.Errorf("create temp directory for preset Dockerfile: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	dockerfilePath := filepath.Join(tmpDir, "Dockerfile")
	if err := os.WriteFile(dockerfilePath, dockerfileContent, 0o600); err != nil {
		return "", fmt.Errorf("write preset Dockerfile to %q: %w", dockerfilePath, err)
	}
	slog.Debug("building image", "tag", presetTag, "context", tmpDir)

	buildCtx, err := archive.TarWithOptions(tmpDir, &archive.TarOptions{})
	if err != nil {
		return "", fmt.Errorf("create build context tar for %q: %w", tmpDir, err)
	}
	defer func() { _ = buildCtx.Close() }()

	err = imageBuild(ctx, cli, buildCtx, version, dockerclient.ImageBuildOptions{
		Tags:      []string{presetTag},
		BuildArgs: buildArgs,
		Labels:    buildLabels(),
		Remove:    true,
	}, ca)
	if err != nil {
		return "", fmt.Errorf("build preset image in %q: %w", tmpDir, err)
	}

	return presetTag, nil
}

// BuildOverlayImage builds the workspace Dockerfile of ws on top of base and
// returns the tag of the result. The optional trailing ca is the CA bundle
// forwarded into the build; see optionalBuildCA.
func BuildOverlayImage(ctx context.Context, base string, ws workspace.Resolved, cas ...*BuildCA) (string, error) {
	if strings.TrimSpace(base) == "" {
		return "", fmt.Errorf("base image is empty")
	}

	if strings.TrimSpace(ws.Dockerfile) == "" {
		return base, nil
	}
	ca, err := optionalBuildCA(cas)
	if err != nil {
		return "", fmt.Errorf("build workspace overlay image: %w", err)
	}
	if err := ca.ValidateSecretSize(); err != nil {
		return "", fmt.Errorf("build workspace overlay image: %w", err)
	}

	_, _ = color.New(color.FgCyan).Printf("Loading workspace Dockerfile from %s...\n", ws.Dockerfile)
	dockerfileContent, err := loadDockerfile(ctx, ws.Dockerfile, ca)
	if err != nil {
		return "", fmt.Errorf("load workspace dockerfile from %q: %w", ws.Dockerfile, err)
	}

	dockerfileContent = injectBaseArg(dockerfileContent)

	// Workspace overlays are rebuilt unconditionally on every workspace startup.
	// We do NOT check whether overlayTag already exists locally and skip the build —
	// that would silently run a stale image when the user edits their Dockerfile
	// but the edit produces a build error. Build failure must abort startup.
	// Daemon-side layer cache already provides the fast path for unchanged Dockerfiles;
	// adding a second cache layer here would only mask user errors.
	//
	// The tag hashes the Dockerfile as the user wrote it; with a CA bundle its
	// suffix carries the bundle digest.
	hash := sha256.Sum256(dockerfileContent)
	hashHex := fmt.Sprintf("%x", hash)
	overlayTag := fmt.Sprintf("jailoc-%s:%s%s", ws.Name, hashHex[:8], ca.tagSuffix())

	engineCli, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		return "", fmt.Errorf("create Docker Engine client for workspace %q overlay build: %w", ws.Name, err)
	}
	defer func() { _ = engineCli.Close() }()

	baseArg := base
	overlayBuildArgs := proxyBuildArgs()
	overlayBuildArgs["BASE"] = &baseArg

	version, err := builderVersion(ctx, engineCli)
	if err != nil {
		return "", err
	}
	if err := requireBuildKit(version, ca); err != nil {
		return "", err
	}

	// The transformed Dockerfile only names the bundle by digest and mounts it
	// as a BuildKit secret; the bundle itself never enters the build context.
	dockerfileContent, err = prepareCADockerfile(ctx, engineCli, dockerfileContent, overlayBuildArgs, ca)
	if err != nil {
		return "", fmt.Errorf("prepare workspace %q Dockerfile: %w", ws.Name, err)
	}

	buildContextDir, cleanupCtx, err := resolveOverlayBuildContext(ws)
	if err != nil {
		return "", fmt.Errorf("determine build context for workspace %q: %w", ws.Name, err)
	}
	defer cleanupCtx()

	buildCtx, dockerfileName, err := overlayBuildContext(buildContextDir, dockerfileContent)
	if err != nil {
		return "", fmt.Errorf("create build context tar for workspace %q from %q: %w", ws.Name, buildContextDir, err)
	}
	defer func() { _ = buildCtx.Close() }()

	_, _ = color.New(color.FgCyan).Printf("Building workspace overlay image (sending build context to Docker daemon)...\n")
	err = imageBuild(ctx, engineCli, buildCtx, version, dockerclient.ImageBuildOptions{
		Tags:       []string{overlayTag},
		BuildArgs:  overlayBuildArgs,
		Labels:     buildLabels(),
		Dockerfile: dockerfileName,
		Remove:     true,
	}, ca)
	if err != nil {
		return "", fmt.Errorf("build workspace overlay image %q from %q: %w", overlayTag, buildContextDir, err)
	}

	return overlayTag, nil
}

// BuildAgentImage installs the pinned npm package or release binary of
// harness h on top of base and returns the tag of the result.
// The optional trailing ca is the CA bundle forwarded into the build; see
// optionalBuildCA.
func BuildAgentImage(ctx context.Context, base string, h agent.Harness, cas ...*BuildCA) (string, error) {
	ca, err := optionalBuildCA(cas)
	if err != nil {
		return "", fmt.Errorf("build agent image: %w", err)
	}
	label := fmt.Sprintf("%s %s", h.Title, h.Version)
	if h.Release != nil {
		r, err := resolveRelease(ctx, githubAPI, *h.Release, h.Version, ca)
		if err != nil {
			return "", fmt.Errorf("resolve the %s release: %w", label, err)
		}
		h.Release = &r
	}
	return buildLayerImage(ctx, base, "jailoc-agent-"+h.Name, label, proxyBuildArgs(), func(user string) []byte {
		return agentDockerfile(h, user)
	}, ca)
}

// BuildDockerImage adds the embedded Docker layer (Docker CE, buildx,
// compose, nftables) on top of base and returns the tag of the result. The
// stage that downloads Docker gets its apt packages from the Ubuntu archive
// mirror, DefaultUbuntuMirror when it is empty. The optional trailing ca is the
// CA bundle forwarded into the build; see optionalBuildCA.
func BuildDockerImage(ctx context.Context, base, mirror string, cas ...*BuildCA) (string, error) {
	ca, err := optionalBuildCA(cas)
	if err != nil {
		return "", fmt.Errorf("build Docker image: %w", err)
	}
	buildArgs := proxyBuildArgs()
	setUbuntuMirror(buildArgs, mirror)
	return buildLayerImage(ctx, base, "jailoc-docker", "Docker", buildArgs, func(user string) []byte {
		return dockerLayerDockerfile(embed.DockerLayer(), user)
	}, ca)
}

// BuildDesktopImage adds the embedded desktop layer (Xvfb, Openbox, xterm and
// the checksum-verified Selkies package) on top of base and returns the tag of
// the result. The base image must be Debian 12 or 13, or Ubuntu 24.04 or 26.04.
// The layer runs apt in base, so it uses the Ubuntu archive mirror already set
// in the embedded base image and takes no mirror of its own. The optional
// trailing ca is the CA bundle forwarded into the build; see optionalBuildCA.
func BuildDesktopImage(ctx context.Context, base string, cas ...*BuildCA) (string, error) {
	ca, err := optionalBuildCA(cas)
	if err != nil {
		return "", fmt.Errorf("build desktop image: %w", err)
	}
	return buildLayerImage(ctx, base, "jailoc-desktop", "desktop", proxyBuildArgs(), func(user string) []byte {
		return desktopLayerDockerfile(embed.DesktopLayer(), embed.SelkiesClipboardPatch(), user)
	}, ca)
}

// buildLayerImage builds the Dockerfile that dockerfile returns for the user
// of base, with buildArgs and base as the BASE build argument, and tags the
// result repo with a hash of the base image ID and the Dockerfile. A non-nil
// ca adds the CA trust steps to the Dockerfile and its digest to the hash and
// the tag.
func buildLayerImage(ctx context.Context, base, repo, label string, buildArgs map[string]*string, dockerfile func(user string) []byte, ca *BuildCA) (string, error) {
	if err := ca.ValidateSecretSize(); err != nil {
		return "", fmt.Errorf("build %s image: %w", label, err)
	}
	if err := EnsureImage(ctx, base); err != nil {
		return "", err
	}
	cli, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		return "", fmt.Errorf("create Docker Engine client for the %s image layer: %w", label, err)
	}
	defer func() { _ = cli.Close() }()
	inspect, err := cli.ImageInspect(ctx, base)
	if err != nil {
		return "", fmt.Errorf("inspect image %s: %w", base, err)
	}
	user := ""
	if inspect.Config != nil {
		user = inspect.Config.User
	}
	version, err := builderVersion(ctx, cli)
	if err != nil {
		return "", err
	}
	if err := requireBuildKit(version, ca); err != nil {
		return "", err
	}
	content := forBuilder(version, dockerfile(user), buildArgs)
	hashInput := []byte(inspect.ID + "\n")
	if ca != nil {
		hashInput = append(hashInput, ca.Digest()+"\n"...)
	}
	hash := sha256.Sum256(append(hashInput, content...))
	tag := fmt.Sprintf("%s:%x%s", repo, hash[:8], ca.tagSuffix())
	// The tag names the base image and the Dockerfile, so an existing image
	// is the result of this build.
	if haveImage(ctx, cli, tag, "") {
		slog.Info("image up to date", "image", tag)
		return tag, nil
	}

	buildArgs["BASE"] = &base
	content, err = prepareCADockerfile(ctx, cli, content, buildArgs, ca)
	if err != nil {
		return "", fmt.Errorf("prepare the %s image layer Dockerfile: %w", label, err)
	}

	tmpDir, err := os.MkdirTemp("", "jailoc-layer-dockerfile-")
	if err != nil {
		return "", fmt.Errorf("create temp directory for the %s image layer: %w", label, err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.WriteFile(filepath.Join(tmpDir, "Dockerfile"), content, 0o600); err != nil {
		return "", fmt.Errorf("write the %s image layer Dockerfile: %w", label, err)
	}
	buildCtx, err := archive.TarWithOptions(tmpDir, &archive.TarOptions{})
	if err != nil {
		return "", fmt.Errorf("create build context tar for %q: %w", tmpDir, err)
	}
	defer func() { _ = buildCtx.Close() }()

	_, _ = color.New(color.FgCyan).Printf("Installing %s into the image...\n", label)
	err = imageBuild(ctx, cli, buildCtx, version, dockerclient.ImageBuildOptions{
		Tags:      []string{tag},
		BuildArgs: buildArgs,
		Labels:    buildLabels(),
		Remove:    true,
	}, ca)
	if err != nil {
		return "", fmt.Errorf("build the %s image layer: %w", label, err)
	}
	return tag, nil
}

// asRoot reports whether a layer on an image with this user must switch to
// root for its installation and back afterwards.
func asRoot(user string) bool {
	return user != "" && user != "root" && user != "0" && !strings.HasPrefix(user, "0:") && !strings.HasPrefix(user, "root:")
}

// layerHead starts a layer Dockerfile. jailoc always passes BASE, so the
// BuildKit check for an ARG without a valid default in FROM only adds noise.
const layerHead = "# check=skip=InvalidDefaultArgInFrom\nARG BASE\n"

// dockerLayerDockerfile appends to stages, which leave the Docker files in
// /out of the docker stage, a final stage that copies them onto BASE and
// installs nftables unless nft is present, as root, restoring the user.
func dockerLayerDockerfile(stages []byte, user string) []byte {
	var b strings.Builder
	b.WriteString(layerHead)
	b.Write(stages)
	b.WriteString("\nFROM ${BASE}\n")
	switchUser := asRoot(user)
	if switchUser {
		b.WriteString("USER root\n")
	}
	fmt.Fprintf(&b, "ARG %s\n", cleanCachesArg)
	fmt.Fprintf(&b, "RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \\\n"+
		"    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \\\n"+
		"    command -v nft >/dev/null || (apt-get update \\\n"+
		"    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends nftables \\\n"+
		"    && if [ -n \"$%s\" ]; then apt-get clean && rm -rf /var/lib/apt/lists/*; fi)\n", cleanCachesArg)
	b.WriteString("COPY --from=docker /out/bin/ /usr/local/bin/\n")
	b.WriteString("COPY --from=docker /out/cli-plugins/ /usr/local/lib/docker/cli-plugins/\n")
	if switchUser {
		fmt.Fprintf(&b, "USER %s\n", user)
	}
	return []byte(b.String())
}

// desktopLayerDockerfile runs run, the RUN fragment of the desktop layer, on
// BASE as root, restoring the user.
func desktopLayerDockerfile(run []byte, clipboardPatch, user string) []byte {
	var b strings.Builder
	b.WriteString(layerHead + "FROM ${BASE}\n")
	switchUser := asRoot(user)
	if switchUser {
		b.WriteString("USER root\n")
	}
	fmt.Fprintf(&b, "ARG %s\n", cleanCachesArg)
	b.Write(run)
	if !bytes.HasSuffix(run, []byte("\n")) {
		b.WriteString("\n")
	}
	patch, _ := json.Marshal([3]string{"python3", "-c", clipboardPatch}) // strings always marshal
	fmt.Fprintf(&b, "RUN %s\n", patch)
	if switchUser {
		fmt.Fprintf(&b, "USER %s\n", user)
	}
	return []byte(b.String())
}

// agentDockerfile installs h as root and restores the base image's user.
func agentDockerfile(h agent.Harness, user string) []byte {
	var b strings.Builder
	b.WriteString(layerHead + "FROM ${BASE}\n")
	switchUser := asRoot(user)
	if switchUser {
		b.WriteString("USER root\n")
	}
	if h.Release != nil {
		b.WriteString(releaseInstall(h.Binary, *h.Release))
	} else {
		// npm installs the pinned version without running curl | bash. npm
		// 11 runs install scripts of global packages only when allowed;
		// harnesses use them to set up their native binaries. The npm cache
		// lives in a BuildKit cache mount; see forBuilder for the classic
		// builder.
		fmt.Fprintf(&b, "ARG %s\n", cleanCachesArg)
		fmt.Fprintf(&b, "RUN --mount=type=cache,target=/root/.npm npm install -g --cache /root/.npm --allow-scripts='%s' '%s@%s' \\\n"+
			"    && if [ -n \"$%s\" ]; then rm -rf /root/.npm; fi\n", h.Package, h.Package, h.Version, cleanCachesArg)
	}
	if switchUser {
		fmt.Fprintf(&b, "USER %s\n", user)
	}
	return []byte(b.String())
}

// releaseInstall returns the RUN instruction that downloads the asset of r
// for the build architecture, checks its checksum and installs its binary
// as /usr/local/bin/binary. The binary belongs to root, so the agent can't
// replace it.
func releaseInstall(binary string, r agent.Release) string {
	var b strings.Builder
	b.WriteString("RUN set -eu; \\\n    case \"$(uname -m)\" in \\\n")
	for _, arch := range agent.ReleaseArchs {
		fmt.Fprintf(&b, "      %s) arch=%s sha=%s ;; \\\n", unameMachine[arch], arch, r.SHA256[arch])
	}
	b.WriteString("      *) echo \"unsupported architecture $(uname -m)\" >&2; exit 1 ;; \\\n" +
		"    esac; \\\n" +
		"    tmp=$(mktemp -d); \\\n")
	fmt.Fprintf(&b, "    curl -fsSL -o \"$tmp/release.tar.gz\" \"https://github.com/%s/releases/download/%s/%s\"; \\\n",
		r.Repo, r.Version, r.AssetName("${arch}"))
	fmt.Fprintf(&b, "    echo \"${sha}  $tmp/release.tar.gz\" | sha256sum -c -; \\\n"+
		"    tar -xzf \"$tmp/release.tar.gz\" -C \"$tmp\" '%s'; \\\n"+
		"    install -m 0755 \"$tmp/%s\" '/usr/local/bin/%s'; \\\n"+
		"    rm -rf \"$tmp\"\n", r.Binary, r.Binary, binary)
	return b.String()
}

// unameMachine is the uname -m output of the architectures of a release.
var unameMachine = map[string]string{"x64": "x86_64", "arm64": "aarch64"}

// injectBaseArg inserts "ARG BASE\n" after any leading parser directives (# syntax=...,
// # escape=..., # check=...) so that ${BASE} is substitutable in FROM instructions without
// breaking directives that must appear before any instruction.
func injectBaseArg(content []byte) []byte {
	const argLine = "ARG BASE\n"
	i := 0
	for i < len(content) {
		lineEnd := i
		for lineEnd < len(content) && content[lineEnd] != '\n' {
			lineEnd++
		}
		if lineEnd < len(content) {
			lineEnd++
		}
		line := strings.TrimSpace(string(content[i:lineEnd]))
		if line == "" || (strings.HasPrefix(line, "#") && strings.Contains(line, "=")) {
			i = lineEnd
			continue
		}
		break
	}
	result := make([]byte, 0, len(content)+len(argLine))
	result = append(result, content[:i]...)
	result = append(result, argLine...)
	result = append(result, content[i:]...)
	return result
}

// overlayBuildContext returns the build context tar of dir with dockerfile
// added at its root under a random name, which it also returns. The
// Dockerfile goes only into the tar stream: writing it into dir would put a
// file jailoc builds from into a directory a workspace may see.
func overlayBuildContext(dir string, dockerfile []byte) (io.ReadCloser, string, error) {
	// The archive of a missing directory is empty, that of a file holds the
	// file; neither is a build context.
	if info, err := os.Stat(dir); err != nil {
		return nil, "", fmt.Errorf("build context: %w", err)
	} else if !info.IsDir() {
		return nil, "", fmt.Errorf("build context %s is not a directory", dir)
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, "", fmt.Errorf("generate Dockerfile name: %w", err)
	}
	name := fmt.Sprintf("jailoc-overlay-%x.Dockerfile", suffix)
	stream, err := archive.TarWithOptions(dir, &archive.TarOptions{})
	if err != nil {
		return nil, "", err
	}
	add := func(_ string, _ *tar.Header, _ io.Reader) (*tar.Header, []byte, error) {
		return &tar.Header{Name: name, Mode: 0o600, Typeflag: tar.TypeReg, ModTime: time.Now()}, dockerfile, nil
	}
	return archive.ReplaceFileTarWrapper(stream, map[string]archive.TarModifierFunc{name: add}), name, nil
}

func resolveOverlayBuildContext(ws workspace.Resolved) (dir string, cleanup func(), err error) {
	if strings.TrimSpace(ws.BuildContext) != "" {
		return ws.BuildContext, func() {}, nil
	}

	sourceKind, err := detectSourceType(ws.Dockerfile)
	if err != nil {
		return "", func() {}, fmt.Errorf("detect dockerfile source type: %w", err)
	}

	if sourceKind == sourceLocal {
		return filepath.Dir(ws.Dockerfile), func() {}, nil
	}

	tmpDir, err := os.MkdirTemp("", "jailoc-overlay-context-")
	if err != nil {
		return "", func() {}, fmt.Errorf("create temporary build context for HTTP dockerfile: %w", err)
	}

	return tmpDir, func() { _ = os.RemoveAll(tmpDir) }, nil
}
