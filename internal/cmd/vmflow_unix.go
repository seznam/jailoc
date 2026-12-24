//go:build darwin || linux

package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fatih/color"
	"golang.org/x/term"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/docker"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/logging"
	"github.com/seznam/jailoc/internal/netbroker"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

const (
	builderCPUs      = 4
	builderMemoryMiB = 4096
)

// builderStateDir is the builder of a workspace: shared by all workspaces,
// or the workspace's own with isolated_build.
func builderStateDir(ws *workspace.Resolved) string {
	if ws.IsolatedBuild {
		return isolatedBuilderDir(vmStateDir(ws.Name))
	}
	return sharedBuilderDir(vmRootDir())
}

// sharedBuilderDir is the state directory of the builder that all workspaces
// without isolated_build share, under the VM root.
func sharedBuilderDir(root string) string { return filepath.Join(root, "builder") }

// isolatedBuilderDir is the state directory of the isolated builder of the
// workspace whose state directory is stateDir. Purging the workspace deletes it
// together with its start lock.
func isolatedBuilderDir(stateDir string) string { return filepath.Join(stateDir, "builder") }

// builderLabel names the builder of workspace, or the shared builder for an
// empty workspace, in messages and as the name of its exports. It has spaces,
// which no workspace name has, so it never names a workspace.
func builderLabel(workspace string) string {
	if workspace == "" {
		return "shared image builder VM"
	}
	return "image builder VM for workspace " + workspace
}

// runUpVM builds the workspace image in a builder VM and boots it as the
// workspace VM.
func runUpVM(ctx context.Context, cfg *config.Config, ws *workspace.Resolved) (err error) {
	upStart := time.Now()
	stateDir := vmStateDir(ws.Name)
	if st, err := runningVM(stateDir); err != nil {
		return err
	} else if st != nil {
		if err := reloadVM(ctx, cfg, ws, false); err != nil {
			return err
		}
		autoManageProxyOnUp(ctx, ws, os.Stdout, os.Stderr)
		return nil
	}
	stopUpLog, err := teeUpLog(stateDir)
	if err != nil {
		return err
	}
	defer func() {
		// The error reaches only the terminal otherwise.
		if err != nil {
			slog.Error("up failed", "workspace", ws.Name, "error", err)
		}
		stopUpLog()
	}()

	// Must run before every generated-file write below.
	if err := validateSecretSources(ws); err != nil {
		return fmt.Errorf("validate secrets for workspace %q: %w", ws.Name, err)
	}
	shares, err := vmShares(ws)
	if err != nil {
		return err
	}
	// Before the build reads its inputs; repeated under the admission lock
	// at boot. The start lock is held until the VM runs or the start fails;
	// the detached supervisor inherits it and keeps it until it is ready.
	startLock, err := admitVM(ctx, cfg, ws, shares)
	if err != nil {
		return err
	}
	defer func() { _ = startLock.Close() }()
	// Written under the start lock: a purge holds it too, so it cannot
	// delete these files between their creation and the boot that needs them.
	// Snapshotted once: the guest copy, image builds, the builder VM and
	// the recorded spec all see the same bundle.
	buildCA, err := prepareCABundle(ws)
	if err != nil {
		return fmt.Errorf("prepare CA bundle for workspace %q: %w", ws.Name, err)
	}
	cacheDir := workspaceCacheDir(ws.Name)
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return fmt.Errorf("create cache directory %q: %w", cacheDir, err)
	}
	if err := writeAgentFiles(ws, cacheDir); err != nil {
		return err
	}
	if err := claimProfile(ws); err != nil {
		return fmt.Errorf("workspace %q: %w", ws.Name, err)
	}
	internal, err := vmGuestData(ws, cacheDir, shares, true)
	if err != nil {
		return err
	}
	checkAgentStateVersion(cfg, ws, shares)
	snapshots, err := vmSnapshots(ws, shares)
	if err != nil {
		return err
	}
	if err := checkSnapshots(ws, snapshots, shares); err != nil {
		return err
	}
	warnDanglingShareLinks(ws, shares, snapshots)
	// Before the image build, so a secret in the copied configuration fails
	// the start early.
	binds, err := stageSnapshots(ctx, ws, stateDir, snapshots, "")
	if err != nil {
		return err
	}

	start := time.Now()
	rt, err := vmRuntime(cfg)
	if err != nil {
		return err
	}
	pruneRuntimeCache(rt)
	logStep("prepare VM runtime", start)
	start = time.Now()
	ref, err := buildWorkspaceImage(ctx, cfg, ws, rt, buildCA)
	if err != nil {
		return err
	}
	logStep("workspace image", start, "ref", ref)

	spec, err := workspaceSpec(ctx, ws, rt, ref, shares, binds, buildCA)
	if err != nil {
		return err
	}
	if buildsImage(cfg, ws) {
		spec.BuildCA = buildCAState(buildCA)
	} else {
		// jailoc built nothing, so a changed bundle changes nothing.
		spec.BuildCA = ""
	}
	spec.Guest.Binds = internal
	if err := configureVMDocker(ws, &spec); err != nil {
		return err
	}
	if err := configureVMDesktop(ws, &spec); err != nil {
		return err
	}
	if ws.ProtectGit {
		pins, readOnly, err := gitProtection(shares, gitInheritedConfig())
		if err != nil {
			return fmt.Errorf("workspace %q: %w", ws.Name, err)
		}
		spec.Guest.Pins = pins
		spec.Guest.ReadOnly = readOnly
		spec.Guest.NoPrivilegeEscalation = true
		_, _ = color.New(color.FgCyan).Println("Protecting Git hooks and config; sudo and Docker are disabled")
	}
	payload, err := secretsPayload(ctx, ws, spec, false)
	if err != nil {
		return err
	}
	// A marker left by an earlier VM would hide an interrupted delivery.
	if err := os.Remove(secretsMarker(stateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reset secrets marker: %w", err)
	}
	start = time.Now()
	// The lock is held until the VM runs, when other processes see its
	// shares. A VM that started during the build without seeing this start
	// fails it here.
	if err := withAdmissionLock(ctx, func() error {
		if err := checkVMAdmission(cfg, ws, shares, vm.RunnerWritableFiles(spec), vmRootDir()); err != nil {
			return err
		}
		if _, err := startSupervisor(ctx, spec, "VM for workspace "+ws.Name, startLock); err != nil {
			return fmt.Errorf("start vm for workspace %q: %w", ws.Name, err)
		}
		return nil
	}); err != nil {
		return err
	}
	logStep("start workspace VM", start)
	if err := archiveLegacyHome(stateDir, ws.Name); err != nil {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: workspace %q: %v\n", ws.Name, err)
	}
	start = time.Now()
	if err := deliverSecrets(ctx, stateDir, payload); err != nil {
		_ = stopSupervisor(stateDir)
		return fmt.Errorf("deliver secrets to workspace %q: %w", ws.Name, err)
	}
	logStep("deliver secrets", start)
	recordAgentStateVersion(cfg, ws, shares)
	logStep("up", upStart, "workspace", ws.Name)
	_, _ = color.New(color.FgGreen).Printf("Workspace %s started\n", ws.Name)
	autoManageProxyOnUp(ctx, ws, os.Stdout, os.Stderr)
	return nil
}

// buildWorkspaceImage runs the image cascade in a builder VM and converts the
// result into the image cache. It returns the image-cache reference.
// With ca, builds run in the managed builder VM, which trusts it.
func buildWorkspaceImage(ctx context.Context, cfg *config.Config, ws *workspace.Resolved, rt vmRuntimeFiles, ca *docker.BuildCA) (string, error) {
	var hostErr error
	if !ws.IsolatedBuild && cfg.VM.Builder != config.BuilderVM {
		hostErr = docker.HostArchitecture(ctx)
	}
	// A configured image used as-is has no build for the bundle to drive, so
	// it must not force the managed builder VM.
	forwardCA := buildsImage(cfg, ws) && ca != nil
	host, why, err := useHostDocker(cfg.VM.Builder, ws.IsolatedBuild, forwardCA, hostErr)
	if err != nil {
		return "", err
	}
	slog.InfoContext(ctx, "image builder selected", "workspace", ws.Name, "host_docker", host, "reason", why)
	if host {
		_, _ = color.New(color.FgCyan).Printf("Building image for workspace %s with the host Docker daemon...\n", ws.Name)
		return importWorkspaceImage(ctx, cfg, ws, ca)
	}
	if hostErr != nil {
		slog.Debug("host Docker not used for the image build", "reason", hostErr)
	}

	dir := builderStateDir(ws)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create builder state dir: %w", err)
	}
	lock, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return "", fmt.Errorf("open builder lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: file descriptors fit in int
		return "", fmt.Errorf("lock builder: %w", err)
	}

	policy := []byte(`{}`)
	label := builderLabel("")
	if ws.IsolatedBuild {
		if policy, err = vmBuilderPolicy(ctx, ws); err != nil {
			return "", err
		}
		label = builderLabel(ws.Name)
	}
	// The builder VM reaches registries through the static defaults proxy
	// only; the host Docker daemon above is not affected.
	upstream := builderUpstreamPolicyProxy(cfg)
	if policy, err = withUpstreamProxy(policy, upstream); err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate jailoc executable: %w", err)
	}
	diskSize, err := builderDiskSize(cfg, ws)
	if err != nil {
		return "", err
	}
	builderCA, err := builderUpstreamBuildCA(ca, upstream)
	if err != nil {
		return "", err
	}
	spec := vm.Spec{
		Kind:       vm.KindBuilder,
		Workspace:  "builder",
		StateDir:   dir,
		Image:      vm.DefaultImage,
		CPUs:       builderCPUs,
		MemoryMiB:  builderMemoryMiB,
		DiskSize:   diskSize,
		Policy:     policy,
		RunnerPath: rt.runner,
		LibDir:     rt.libDir,
		ImageCache: filepath.Join(vmRootDir(), "images"),
		Broker:     []string{exe, "netbroker"},
		// The builder restarts with each workspace's external bundle, so
		// pulls behind a TLS-intercepting proxy work in the shared builder
		// too. The digest restarts it when the bundle changes at the same path;
		// the bundle itself is written once the start is admitted.
		CABundleDigest: builderCA.Digest(),
		UpstreamProxy:  upstream != nil,
	}
	if ws.IsolatedBuild {
		spec.Workspace = ws.Name + "-builder"
	}
	start := time.Now()
	st, err := startBuilder(ctx, cfg, ws, &spec, label, builderCA)
	if err != nil {
		return "", fmt.Errorf("start image builder: %w", err)
	}
	logStep("start builder VM", start)
	defer func() {
		slog.Log(ctx, logging.LevelTrace, "cleaning up image builder", "workspace", spec.Workspace)
		if err := stopSupervisor(dir); err != nil {
			slog.Log(ctx, logging.LevelTrace, "image builder cleanup failed", "workspace", spec.Workspace)
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: stop image builder: %v\n", err)
			return
		}
		slog.Log(ctx, logging.LevelTrace, "image builder cleanup finished", "workspace", spec.Workspace)
	}()
	restoreHost, err := setDockerHost(st.DockerSocket)
	if err != nil {
		return "", err
	}
	defer restoreHost()
	// The builder lock is held until return, so the maintenance of the
	// builder's own daemon is serialized with every other build in this
	// HOME. The host daemon is never maintained: other tools and HOMEs share it.
	ref, err := withBuilderMaintenance(ctx, func(ctx context.Context, phase string) {
		maintainBuilderDaemon(ctx, spec.DiskSize, phase, os.Stdout, os.Stderr)
	}, func() (string, error) {
		return importWorkspaceImage(ctx, cfg, ws, builderCA)
	})
	if errors.Is(err, docker.ErrImagePull) && ctx.Err() == nil {
		return "", builderPullError(err, label, ws.IsolatedBuild, vm.TrafficLog(dir))
	}
	return ref, err
}

// startBuilder boots the image builder VM of spec for the build of ws and
// returns once it is ready. The caller holds the broad builder lock, which
// serializes the builds that use this builder; it is taken before the
// admission lock and never waited for below it. Under the admission lock the
// start is admitted like that of a workspace VM (reserveBuilder), and the
// detached supervisor inherits the start lock until it is ready
// (startSupervisor). The CA bundle is written only after the admission: a
// live earlier builder may still read it.
func startBuilder(ctx context.Context, cfg *config.Config, ws *workspace.Resolved, spec *vm.Spec, label string, ca *docker.BuildCA) (*vm.State, error) {
	var st *vm.State
	err := withAdmissionLock(ctx, func() error {
		lock, err := reserveBuilder(cfg, ws, *spec, label, vmRootDir())
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
		if spec.CABundle, err = writeBuilderCABundle(spec.StateDir, ca); err != nil {
			return err
		}
		st, err = startSupervisor(ctx, *spec, label, lock)
		return err
	})
	return st, err
}

func builderPullError(err error, label string, isolated bool, trafficLog string) error {
	hint := fmt.Sprintf("The pull ran in the %s. Check %s for network decisions.", label, trafficLog)
	if !isolated {
		hint += "\nThe shared builder does not apply workspace network rules. If the registry is on a private network, set isolated_build = true and allow it in the workspace network settings. If you allow it by hostname and it resolves to a private address, configure internal_zones for its trusted DNS zones."
	}
	hint += "\nIf the image exists only in the host Docker daemon, push it to a registry the builder can reach."
	return fmt.Errorf("%w\n%s", err, hint)
}

// useHostDocker reports whether the workspace image is built with the host
// Docker daemon. isolated_build always uses its own builder VM; "auto" uses
// the host daemon when hostErr is nil. With ca_bundle forwarding the build
// runs in the managed builder VM, and builder = "docker" is rejected because
// jailoc never modifies the host Docker daemon. The reason names the setting
// or condition that decided, for the log.
func useHostDocker(builder string, isolated, forwardCA bool, hostErr error) (host bool, why string, err error) {
	switch {
	case forwardCA && builder == config.BuilderDocker:
		return false, "", fmt.Errorf("[vm] builder = \"docker\" cannot be used when ca_bundle forwarding is active: jailoc forwards ca_bundle into its builder VM and never modifies the host Docker daemon; set [vm] builder = \"auto\" or \"vm\", or set ca_bundle = false")
	case isolated:
		return false, "isolated_build", nil
	case builder == config.BuilderVM:
		return false, `[vm] builder = "vm"`, nil
	case forwardCA:
		return false, "ca_bundle", nil
	case builder == config.BuilderDocker && hostErr != nil:
		return false, "", fmt.Errorf(`[vm] builder = "docker": %w`, hostErr)
	case hostErr != nil:
		return false, "host Docker unavailable", nil
	default:
		return true, "host Docker available", nil
	}
}

// writeBuilderCABundle writes ca into dir for the builder VM and returns its
// path. With a nil ca it removes any bundle a previous workspace left in the
// shared builder directory and returns an empty path.
func writeBuilderCABundle(dir string, ca *docker.BuildCA) (string, error) {
	destination := filepath.Join(dir, caBundleFilename)
	if ca == nil {
		return "", removeCABundle(destination)
	}
	if err := writeCABundleAtomically(destination, ca.PEM()); err != nil {
		return "", fmt.Errorf("write builder CA bundle: %w", err)
	}
	return destination, nil
}

// importWorkspaceImage resolves and builds the workspace image with the
// Docker daemon selected by DOCKER_HOST and converts it into the VM image
// cache.
// The optional ca is the external CA bundle the builds and pulls trust.
func importWorkspaceImage(ctx context.Context, cfg *config.Config, ws *workspace.Resolved, cas ...*docker.BuildCA) (string, error) {
	var ca *docker.BuildCA
	if len(cas) > 0 {
		ca = cas[0]
	}
	_, _ = color.New(color.FgCyan).Printf("Resolving image for workspace %s...\n", ws.Name)
	finalImage, chain, err := ResolveAndLayerImage(ctx, cfg, ws, appVersion, ca)
	if err != nil {
		return "", fmt.Errorf("resolve image for workspace %q: %w", ws.Name, err)
	}
	start := time.Now()
	if err := docker.EnsureImage(ctx, finalImage); err != nil {
		return "", err
	}
	logStep("ensure image", start, "image", finalImage)
	id, err := docker.ImageID(ctx, finalImage)
	if err != nil {
		return "", err
	}
	ref := vm.RootFSRef(id)
	start = time.Now()
	var phases importPhases
	progressDisplay := newImportProgressDisplay(
		os.Stderr,
		term.IsTerminal(int(os.Stderr.Fd())), //nolint:gosec // G115: file descriptors fit in int
		func() int {
			width, _, err := term.GetSize(int(os.Stderr.Fd())) //nolint:gosec // G115: file descriptors fit in int
			if err != nil {
				return 0
			}
			return width
		},
	)
	err = vm.ImportImage(ctx, filepath.Join(vmRootDir(), "images"), ref, func(w io.Writer) error {
		warnLargeImage(ctx, finalImage, dockerfileBase(chain))
		_, _ = color.New(color.FgCyan).Printf("Converting image %s for the workspace VM...\n", finalImage)
		// Not earlier: ImportImage waits for other imports before it calls save.
		phases.start = time.Now()
		progressDisplay.start()
		_, err := docker.SaveImage(ctx, finalImage, w)
		return err
	}, func(p vm.ImportProgress) {
		phases.update(p, time.Now())
		progressDisplay.update(p)
	})
	progressDisplay.stop()
	if err != nil {
		return "", err
	}
	phases.log(time.Now())
	logStep("import image into VM cache", start, "ref", ref, "cached", phases.converting.IsZero())
	start = time.Now()
	pruneImageCache(ref)
	logStep("prune images", start)
	return ref, nil
}

// Sizes of what the user adds to an image above which jailoc warns before
// converting it: the conversion reads every new layer, and each layer is one
// more mount that file lookups in the VM pass through.
const (
	largeImageLayers = 20
	largeImageBytes  = 5 << 30
)

// warnLargeImage logs the size of image and warns on stderr when the user's
// part of it is large: the layers the workspace Dockerfile adds to parent,
// or all of image when it is used as is (parent is empty). The base image and
// the layers jailoc adds do not count.
func warnLargeImage(ctx context.Context, image, parent string) {
	layers, size, err := docker.ImageSize(ctx, image)
	if err != nil {
		slog.Debug("image size unknown", "image", image, "error", err)
		return
	}
	slog.Info("workspace image", "image", image, "layers", layers, "bytes", size)
	subject := "image " + image + " has"
	if parent != "" {
		if parent == image {
			// No workspace Dockerfile.
			return
		}
		baseLayers, baseSize, err := docker.ImageSize(ctx, parent)
		if err != nil {
			slog.Debug("image size unknown", "image", parent, "error", err)
			return
		}
		layers, size = layers-baseLayers, size-baseSize
		subject = "the workspace Dockerfile adds"
		slog.Info("workspace Dockerfile layers", "image", image, "base", parent, "layers", layers, "bytes", size)
	}
	if msg := largeImageWarning(subject, layers, size); msg != "" {
		slog.Warn("large workspace image", "image", image, "layers", layers, "bytes", size)
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: %s\n", msg)
	}
}

// dockerfileBase returns the image the workspace Dockerfile was built on,
// from the chain ResolveAndLayerImage returns: the image before the final
// one, which is the final one itself without a workspace Dockerfile. An image
// used as is has none.
func dockerfileBase(chain []string) string {
	if len(chain) < 2 {
		return ""
	}
	return chain[len(chain)-2]
}

// largeImageWarning returns the warning that subject, such as "image x has",
// that many layers and bytes, or "" when they are not large.
func largeImageWarning(subject string, layers int, size int64) string {
	var what []string
	if layers > largeImageLayers {
		what = append(what, fmt.Sprintf("%d layers", layers))
	}
	if size > largeImageBytes {
		what = append(what, formatBytes(size))
	}
	if len(what) == 0 {
		return ""
	}
	return fmt.Sprintf("%s %s; converting it for the VM takes a while, and each layer slows down file lookups in the VM. "+
		"Fewer RUN steps or a multi-stage build make it faster to convert and boot", subject, strings.Join(what, " and "))
}

// importPhases times the export from Docker and the layer conversion of an
// image import from its progress reports.
type importPhases struct {
	start      time.Time
	converting time.Time // first conversion report; zero while exporting
	bytes      int64
	layers     int
}

func (p *importPhases) update(progress vm.ImportProgress, now time.Time) {
	switch progress.Phase {
	case vm.PhaseSave:
		p.bytes = progress.Bytes
	case vm.PhaseExtract:
		if p.converting.IsZero() {
			p.converting = now
		}
		p.layers = progress.Total
	}
}

// log logs the phases of an import that finished at now; an image already
// in the cache has none.
func (p *importPhases) log(now time.Time) {
	if p.converting.IsZero() {
		return
	}
	logDuration("export image from Docker", p.converting.Sub(p.start), "bytes", p.bytes)
	logDuration("convert image layers", now.Sub(p.converting), "new_layers", p.layers)
}

type importProgressDisplay struct {
	w           io.Writer
	interactive bool
	width       func() int
	now         func() time.Time

	mu       sync.Mutex
	progress vm.ImportProgress
	started  time.Time
	running  bool
	frame    int
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

func newImportProgressDisplay(w io.Writer, interactive bool, width func() int) *importProgressDisplay {
	return &importProgressDisplay{
		w:           w,
		interactive: interactive,
		width:       width,
		now:         time.Now,
		started:     time.Now(),
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
}

func (d *importProgressDisplay) start() {
	if !d.interactive {
		return
	}
	d.mu.Lock()
	d.started = d.now()
	d.running = true
	d.mu.Unlock()
	go d.animate()
}

func (d *importProgressDisplay) animate() {
	ticker := time.NewTicker(spinnerInterval)
	defer ticker.Stop()
	defer close(d.doneCh)
	for {
		select {
		case <-ticker.C:
			d.redraw()
		case <-d.stopCh:
			return
		}
	}
}

func (d *importProgressDisplay) update(progress vm.ImportProgress) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.progress = progress
}

func (d *importProgressDisplay) redraw() {
	if !d.interactive {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	frame := spinnerFrames[d.frame%len(spinnerFrames)]
	d.frame++
	seconds := int(d.now().Sub(d.started) / time.Second)
	line := truncateImportProgress(formatImportProgress(frame, d.progress, seconds), d.width())
	_, _ = fmt.Fprint(d.w, "\r\x1b[2K", line)
}

func (d *importProgressDisplay) stop() {
	if !d.interactive {
		return
	}
	d.mu.Lock()
	running := d.running
	d.mu.Unlock()
	if !running {
		return
	}
	d.stopOnce.Do(func() { close(d.stopCh) })
	<-d.doneCh
	d.erase()
}

func (d *importProgressDisplay) erase() {
	if d.interactive {
		_, _ = io.WriteString(d.w, "\r\x1b[2K")
	}
}

func formatImportProgress(frame rune, p vm.ImportProgress, seconds int) string {
	switch p.Phase {
	case vm.PhaseExtract:
		if p.Total > 0 {
			return fmt.Sprintf("  %c Converting image layers (%d/%d)… %ds", frame, p.Layers, p.Total, seconds)
		}
		return fmt.Sprintf("  %c Linking image layers… %ds", frame, seconds)
	default:
		if p.Bytes > 0 {
			return fmt.Sprintf("  %c Exporting image from Docker (%s)… %ds", frame, formatBytes(p.Bytes), seconds)
		}
		return fmt.Sprintf("  %c Exporting image from Docker… %ds", frame, seconds)
	}
}

func formatBytes(bytes int64) string {
	const (
		kib = int64(1 << 10)
		mib = int64(1 << 20)
		gib = int64(1 << 30)
	)
	switch {
	case bytes < kib:
		return "< 1 KiB"
	case bytes < mib:
		return fmt.Sprintf("%d KiB", bytes/kib)
	case bytes < gib:
		return fmt.Sprintf("%d MiB", bytes/mib)
	case bytes%gib == 0:
		return fmt.Sprintf("%d GiB", bytes/gib)
	default:
		return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(gib))
	}
}

func truncateImportProgress(line string, width int) string {
	runes := []rune(line)
	if width <= 0 || len(runes) <= width {
		return line
	}
	if width == 1 {
		return "…"
	}
	return string(runes[:width-1]) + "…"
}

// pruneImageCache removes workspace images that no workspace or
// builder spec uses any more. Failures only warn: the cache is an
// optimisation.
func pruneImageCache(current string) {
	specs, err := vmSpecs()
	if err != nil {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: prune VM image cache skipped: %v\n", err)
		return
	}
	res, err := vm.PruneImages(filepath.Join(vmRootDir(), "images"), imageKeep(specs, current))
	if err != nil {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: prune VM image cache: %v\n", err)
		return
	}
	if res.Images > 0 || res.Layers > 0 {
		_, _ = color.New(color.FgCyan).Printf("Removed %d unused workspace image(s) and %d unused layer(s) from the VM image cache\n", res.Images, res.Layers)
	}
}

// pruneRuntimeCache removes unpacked VM runtimes and extracted guest binaries
// unused for seven days that no workspace or builder spec references.
func pruneRuntimeCache(rt vmRuntimeFiles) {
	specs, err := vmSpecs()
	if err != nil {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: prune VM runtime cache skipped: %v\n", err)
		return
	}
	keep := runtimeKeep(specs, append([]string{rt.runner, rt.guest}, filepath.SplitList(rt.libDir)...)...)
	for _, sub := range runtimeCacheDirs {
		if _, err := vm.PruneCacheDirs(filepath.Join(vmRootDir(), sub), keep); err != nil {
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: prune VM %s cache: %v\n", sub, err)
		}
	}
}

// runtimeCacheDirs are the directories of vmRootDir holding unpacked VM
// runtimes and extracted guest binaries.
var runtimeCacheDirs = []string{"runtime", "guest"}

// vmSpecs reads the specs of all workspace and builder VMs that have one.
// The state directories are listed literally (vmStateDirs), not globbed, so
// glob metacharacters in the home path cannot hide a spec. A spec that exists
// but cannot be read is an error: what it references is unknown, so nothing
// may be pruned.
func vmSpecs() ([]*vm.Spec, error) {
	dirs, err := vmStateDirs(vmRootDir())
	if err != nil {
		return nil, err
	}
	var specs []*vm.Spec
	for _, dir := range dirs {
		spec, err := vm.ReadSpec(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read %s: %w", vm.SpecFile(dir), err)
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// imageKeep lists the images the specs boot, plus extra.
func imageKeep(specs []*vm.Spec, extra ...string) []string {
	keep := extra
	for _, spec := range specs {
		keep = append(keep, spec.Image)
	}
	return keep
}

// runtimeKeep lists the runtime and guest binary paths the specs use, plus
// extra.
func runtimeKeep(specs []*vm.Spec, extra ...string) []string {
	keep := extra
	for _, spec := range specs {
		keep = append(append(keep, spec.RunnerPath, spec.GuestBinary), filepath.SplitList(spec.LibDir)...)
	}
	return keep
}

// workspaceSpec describes the workspace VM booting ref.
func workspaceSpec(ctx context.Context, ws *workspace.Resolved, rt vmRuntimeFiles, ref string, shares []vm.Share, snapshots []guest.Snapshot, ca *docker.BuildCA) (vm.Spec, error) {
	exe, err := os.Executable()
	if err != nil {
		return vm.Spec{}, fmt.Errorf("locate jailoc executable: %w", err)
	}
	memMiB, err := vmMemoryMiB(ws.Memory)
	if err != nil {
		return vm.Spec{}, err
	}
	diskSize, err := vmDockerDiskSize(ws.DockerDisk)
	if err != nil {
		return vm.Spec{}, err
	}
	stateDiskSize, err := vmStateDiskSize(ws.StateDisk)
	if err != nil {
		return vm.Spec{}, err
	}
	cacheDiskSize, err := vmCacheDiskSize(ws.CacheDisk)
	if err != nil {
		return vm.Spec{}, err
	}
	policy, err := vmPolicy(ctx, ws)
	if err != nil {
		return vm.Spec{}, err
	}
	workDir := "/home/agent"
	if len(ws.Paths) > 0 {
		workDir = ws.Paths[0]
	}
	g := &guest.Config{
		Hostname:  ws.Name,
		User:      "agent",
		UID:       defaultAgentID,
		GID:       defaultAgentID,
		IDMap:     hostIDMap(),
		Home:      "/home/agent",
		WorkDir:   workDir,
		Snapshots: snapshots,
		Tmpfs:     slices.Clone(ws.Agent.TmpfsDirs),
		Env:       append([]string{"JAILOC=1", "JAILOC_WORKSPACE=" + ws.Name}, ws.Agent.Env...),
		IPv6:      ws.IPv6,
		TimeZone:  workspaceTimeZone(ws.TimeZone),
		CacheDir:  guestUserCache,
		Tmp:       workspaceTmp(ws),
	}
	switch ws.Agent.TUIPlugin {
	case agent.OpenCode1TUI:
		g.Env = append(g.Env, ws.Agent.TUIPlugin.Env()+"="+filepath.Join(guestCacheDir, "tui-container.json"))
	case agent.OpenCode2TUI:
		content, err := cliConfigContent(ws)
		if err == nil && len(scanData("cli.json", []byte(content), agentSecretScan, true)) > 0 {
			err = errors.New("the plugins list of cli.json or tui.json holds what looks like a secret")
		}
		if err != nil {
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: not loading the jailoc TUI plugin: %v\n", err)
		} else {
			g.Env = append(g.Env, ws.Agent.TUIPlugin.Env()+"="+content)
		}
	}
	if _, err := os.Stat(filepath.Join(config.ConfigDir(), "workspaces", ws.Name, caBundleFilename)); err == nil {
		g.CABundle = filepath.Join(guestConfigDir, caBundleFilename)
	}
	// With the upstream proxy the guest trusts the bundle the VM composes
	// from the host bundle and the proxy's CA once the broker is ready, even
	// when there is no host bundle: the proxy's CA is known only then.
	upstream := ws.UpstreamProxy != nil
	var caBase string
	if upstream {
		g.CABundle = vm.GuestUpstreamBundle
		caBase = workspaceCABundle(ws)
	}
	agent := vmSSHAgent(ws)
	g.SSHAgent = agent != ""
	gpgAgent := vmGPGAgent(ctx, ws)
	g.GPGAgent = gpgAgent != ""
	hostServices := vmHostServices(ws)
	for _, s := range hostServices {
		g.HostPorts = append(g.HostPorts, s.GuestPort)
	}
	g.Desktop = guestDesktop(ws)
	g.Services = guestServices(ws.Services)
	// The relay and its broker forward exist in every workspace VM, so a
	// reload can add proxy routes later; without routes its allowlist is empty.
	// The desktop route is one of the routes, so its port is on the allowlist.
	g.ProxyRelay = &guest.ProxyRelay{Ports: proxyRelayPorts(ws.Proxy)}
	spec := vm.Spec{
		Kind:          vm.KindWorkspace,
		Workspace:     ws.Name,
		StateDir:      vmStateDir(ws.Name),
		Image:         ref,
		CPUs:          uint32(math.Ceil(ws.CPU)),
		MemoryMiB:     memMiB,
		DiskSize:      diskSize,
		Shares:        shares,
		Policy:        policy,
		RunnerPath:    rt.runner,
		LibDir:        rt.libDir,
		ImageCache:    filepath.Join(vmRootDir(), "images"),
		Broker:        []string{exe, "netbroker"},
		GuestBinary:   rt.guest,
		GuestProtocol: guest.Protocol,
		BrokerPolicy:  netbroker.PolicyVersion,
		Agent:         ws.Agent.Name,
		Guest:         g,
		Forwards:      vmForwards(ws.Ports),
		SSHAgent:      agent,
		GPGAgent:      gpgAgent,
		HostServices:  hostServices,
		BuildCA:       buildCAState(ca),
		ChromeVersion: ws.Desktop.ChromeVersion,
		UpstreamProxy: upstream,
		CABundle:      caBase,
	}
	if ws.TmpStorage == config.TmpStorageDisk {
		spec.TmpDiskSize = ws.TmpSizeBytes
	}
	stateDirs, cache := workspaceStorageDisks(ws, shares)
	if len(stateDirs) > 0 {
		spec.StateDisk = true
		spec.StateDiskSize = stateDiskSize
		g.State = &guest.StateDisk{Agent: cmp.Or(ws.Agent.Builtin, ws.Agent.Name), Dirs: stateDirs, Ephemeral: ws.AgentProfile != nil && ws.AgentProfile.Ephemeral()}
	}
	if cache {
		spec.CacheDisk = true
		spec.CacheDiskSize = cacheDiskSize
		g.Cache = &guest.CacheDisk{}
	}
	if ws.AgentProfile != nil {
		spec.Profile, _ = ws.AgentProfile.Name()
		spec.EphemeralProfile = ws.AgentProfile.Ephemeral()
	}
	return spec, nil
}

// vmSSHAgent returns the host SSH agent socket to relay into the workspace
// VM, or "" when ssh_auth_sock is off or no agent is running.
func vmSSHAgent(ws *workspace.Resolved) string {
	if !ws.SSHAuthSock {
		return ""
	}
	sock := os.Getenv("SSH_AUTH_SOCK")
	if info, err := os.Stat(sock); sock == "" || err != nil || info.Mode()&os.ModeSocket == 0 { //nolint:gosec // G703: the user's own SSH_AUTH_SOCK
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: ssh_auth_sock is enabled but SSH_AUTH_SOCK does not name a running agent; the workspace starts without one\n")
		return ""
	}
	return sock
}

// vmHostServices returns the host_ports relays of the workspace VM and warns
// about targets that hand the agent broad control of the host.
func vmHostServices(ws *workspace.Resolved) []vm.HostService {
	var out []vm.HostService
	for _, t := range ws.HostPorts {
		s := vm.HostService{GuestPort: uint16(t.Guest)} //nolint:gosec // G115: validated to 1-65535
		target := fmt.Sprintf("127.0.0.1:%d", t.HostPort)
		if t.Socket != "" {
			s.Path = t.Socket
			target = t.Socket
			if info, err := os.Stat(t.Socket); err != nil || info.Mode()&os.ModeSocket == 0 {
				_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: host_ports %d: %s is not a socket yet; connections fail until it exists\n", t.Guest, t.Socket)
			}
		} else {
			s.TCP = target
		}
		if why := t.Dangerous(); why != "" {
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: host_ports %d relays to %s: %s\n", t.Guest, target, why)
		}
		out = append(out, s)
	}
	return out
}

// workspaceCABundle is the materialized CA bundle of the workspace, or "".
func workspaceCABundle(ws *workspace.Resolved) string {
	path := filepath.Join(config.ConfigDir(), "workspaces", ws.Name, caBundleFilename)
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// secretsPayload reads the workspace environment and secret values on the
// host. Env secrets go to the session environment only, file secrets to
// /run/secrets. Values stay in memory.
func secretsPayload(ctx context.Context, ws *workspace.Resolved, spec vm.Spec, purgeCache bool) (guest.Secrets, error) {
	if purgeCache {
		if err := purgeWorkspaceSecretCache(ctx, ws); err != nil {
			return guest.Secrets{}, err
		}
	}
	payload := guest.Secrets{Env: append([]string{}, ws.Env...), Files: map[string][]byte{}}
	if spec.SSHAgent != "" {
		payload.Env = append(payload.Env, "SSH_AUTH_SOCK="+guest.SSHAgentSocket)
	}
	if spec.GPGAgent != "" {
		payload.GPGPublicKeys = gpgPublicKeys(ctx)
	}
	if spec.Guest != nil && spec.Guest.CABundle != "" {
		payload.Env = append(payload.Env, "NODE_USE_SYSTEM_CA=1")
	}
	for _, s := range ws.Secrets {
		value, err := readSecret(ctx, ws.Name, s, purgeCache)
		if err != nil {
			return guest.Secrets{}, err
		}
		if s.Kind == workspace.SecretKindEnv {
			payload.Env = append(payload.Env, s.Name+"="+string(value))
		} else {
			payload.Files[s.Name] = value
		}
	}
	if spec.Guest != nil && spec.Guest.CABundle != "" {
		payload.Env = appendUnsetEnv(payload.Env, caBundleEnv())
	}
	return payload, nil
}

// caBundleEnv sets guest.CABundleVars to the guest's system CA bundle.
func caBundleEnv() []string {
	env := make([]string, 0, len(guest.CABundleVars))
	for _, k := range guest.CABundleVars {
		env = append(env, k+"="+guest.SystemCABundle)
	}
	return env
}

// appendUnsetEnv appends the entries of add whose keys env does not set, so
// a workspace's own env or secret wins.
func appendUnsetEnv(env, add []string) []string {
	set := make(map[string]bool, len(env))
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		set[k] = true
	}
	for _, e := range add {
		if k, _, _ := strings.Cut(e, "="); !set[k] {
			env = append(env, e)
		}
	}
	return env
}

// secretsMarker exists while the running workspace VM holds the secrets of
// its latest delivery.
func secretsMarker(stateDir string) string { return filepath.Join(stateDir, "secrets-delivered") }

// deliverSecrets sends payload to the guest over SSH, which replaces the
// previous environment and secrets, and records the delivery. The supervisor
// learns the secret values first, so it redacts them from console.log before
// the guest can print them.
func deliverSecrets(ctx context.Context, stateDir string, payload guest.Secrets) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode secrets: %w", err)
	}
	if err := vm.SendConsoleSecrets(ctx, stateDir, guest.SecretsValues(payload)); err != nil {
		return fmt.Errorf("register secrets for console redaction: %w", err)
	}
	client, err := vm.DialSSH(ctx, stateDir)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open ssh session: %w", err)
	}
	defer func() { _ = sess.Close() }()
	sess.Stdin = strings.NewReader(string(data))
	var stderr strings.Builder
	sess.Stderr = &stderr
	if err := sess.Run(guest.BinaryPath + " secrets"); err != nil {
		return fmt.Errorf("%w: %s", err, escapeLines(strings.TrimSpace(stderr.String())))
	}
	// The guest writes stderr, so control characters are escaped before
	// they reach the host terminal.
	for line := range strings.Lines(strings.TrimSpace(stderr.String())) {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: %s\n", escapeVisible(strings.TrimSpace(line)))
	}
	if err := os.WriteFile(secretsMarker(stateDir), nil, 0o600); err != nil {
		return fmt.Errorf("record secrets delivery: %w", err)
	}
	return nil
}

// ensureSecrets delivers the secrets to a running workspace VM that never
// received them, for example when jailoc was interrupted between booting the
// VM and delivering them.
func ensureSecrets(ctx context.Context, ws *workspace.Resolved) error {
	stateDir := vmStateDir(ws.Name)
	if _, err := os.Stat(secretsMarker(stateDir)); err == nil {
		return nil
	}
	if err := validateSecretSources(ws); err != nil {
		return fmt.Errorf("validate secrets for workspace %q: %w", ws.Name, err)
	}
	spec, err := vm.ReadSpec(stateDir)
	if err != nil {
		return err
	}
	payload, err := secretsPayload(ctx, ws, *spec, false)
	if err != nil {
		return err
	}
	if err := deliverSecrets(ctx, stateDir, payload); err != nil {
		return fmt.Errorf("deliver secrets to workspace %q: %w", ws.Name, err)
	}
	return nil
}

// shellJoin quotes args for the guest's /bin/sh -c.
func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// downVM stops the workspace VM; purge also deletes its state, persistent
// home directories, isolated builder and the files jailoc generated for it in
// the cache and configuration directories.
func downVM(ctx context.Context, ws *workspace.Resolved, purge bool) error {
	stateDir := vmStateDir(ws.Name)
	if purge {
		release, err := lockPurge(stateDir, ws.Name)
		if err != nil {
			return err
		}
		defer release()
	}
	st, err := runningVM(stateDir)
	if err != nil {
		return err
	}
	if st == nil && !purge {
		_, _ = color.New(color.FgYellow).Printf("Workspace %s is not running\n", ws.Name)
		return nil
	}
	if st != nil {
		_, _ = color.New(color.FgCyan).Printf("Stopping workspace %s...\n", ws.Name)
	}
	if err := stopSupervisor(stateDir); err != nil {
		return err
	}
	if spec, err := vm.ReadSpec(stateDir); err == nil && spec.Profile != "" {
		if err := releaseProfile(ws.Name, spec.Profile); err != nil {
			return fmt.Errorf("workspace %q: %w", ws.Name, err)
		}
	}
	builderDir := isolatedBuilderDir(stateDir)
	if err := stopSupervisor(builderDir); err != nil {
		return err
	}
	if purge {
		if err := checkBuilderGone(builderDir, ws.Name); err != nil {
			return err
		}
		if err := checkVMGone(stateDir, ws.Name); err != nil {
			return err
		}
		purgeErr := purgeWorkspaceSecretCache(ctx, ws)
		purgeWorkspaceAgentStateVersions(stateDir)
		if err := vm.RemoveTree(stateDir); err != nil {
			return errors.Join(purgeErr, fmt.Errorf("delete vm state: %w", err), purgeWorkspaceHostFiles(ws.Name))
		}
		if err := purgeWorkspaceHostFiles(ws.Name); err != nil {
			return errors.Join(purgeErr, err)
		}
		if purgeErr != nil {
			return purgeErr
		}
		_, _ = color.New(color.FgGreen).Printf("Workspace %s VM deleted\n", ws.Name)
		pruneBackgroundProxy()
		return nil
	}
	_, _ = color.New(color.FgGreen).Printf("Workspace %s stopped\n", ws.Name)
	pruneBackgroundProxy()
	return nil
}

// purgeWorkspaceHostFiles deletes the per-workspace directories jailoc wrote
// outside the VM state: the generated TUI files in the cache directory and
// the materialized CA bundle next to the active configuration file. The
// workspace's entry in the configuration file and the secret cache lock and
// generation files beside the VM state stay; the generation guards against
// commands started before the purge repopulating the secret cache.
func purgeWorkspaceHostFiles(name string) error {
	var errs []error
	for _, dir := range []string{
		workspaceCacheDir(name),
		filepath.Join(config.ConfigDir(), "workspaces", name),
	} {
		if err := vm.RemoveTree(dir); err != nil {
			errs = append(errs, fmt.Errorf("delete workspace files: %w", err))
		}
	}
	return errors.Join(errs...)
}

// checkBuilderGone fails while the isolated builder of workspace name in
// builderDir starts or runs, so a purge never deletes the tree of a builder
// in use. A detached builder holds its inherited start lock from its spawn,
// before it writes any state, so the lock is checked before the state; an
// orphaned runner outlives its supervisor and shows only in the runner state.
func checkBuilderGone(builderDir, name string) error {
	held, err := startLockHeld(builderDir)
	if err != nil {
		return fmt.Errorf("isolated builder of workspace %q: %w", name, err)
	}
	if held {
		return fmt.Errorf("the isolated builder of workspace %q is being started; wait for it to finish before purging", name)
	}
	alive, err := vmAlive(builderDir)
	if err != nil {
		return fmt.Errorf("isolated builder of workspace %q: %w", name, err)
	}
	if alive {
		return fmt.Errorf("the isolated builder VM of workspace %q still runs; stop its processes before purging", name)
	}
	return nil
}

// statusVM prints the agent of the workspace, whether its VM runs and, for a
// running VM, its resources, sessions and whether it runs the current
// configuration; for a stopped VM, when and why it stopped.
func statusVM(ctx context.Context, ws *workspace.Resolved) error {
	stateDir := vmStateDir(ws.Name)
	st, err := runningVM(stateDir)
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir() // without a home directory paths stay absolute
	fmt.Printf("Workspace: %s\n", ws.Name)
	fmt.Printf("Backend:   vm\n")
	fmt.Printf("Agent:     %s\n", agentLabel(ws))
	if st == nil {
		last, err := vm.ReadState(stateDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Printf("State:     %s\n", stoppedLabel(last))
		if last != nil && last.Error != "" {
			fmt.Printf("Error:     %s\n", last.Error)
		}
		fmt.Printf("Data:      %s\n", shortenHome(stateDir, home))
		return nil
	}
	fmt.Printf("State:     running (supervisor pid %d)\n", st.PID)
	fmt.Printf("Started:   %s (up %s)\n", st.Updated.Local().Format(time.RFC3339), formatUptime(time.Since(st.Updated)))
	spec, err := vm.ReadSpec(stateDir)
	if err != nil {
		return err
	}
	fmt.Printf("Resources: %s\n", resourcesLabel(*spec))
	fmt.Printf("Profile:   %s\n", profileLabel(*spec))
	fmt.Printf("Tmp:       %s\n", tmpStatus(ctx, stateDir, *spec))
	if label := proxyStatusLabel(ws); label != "" {
		fmt.Printf("Proxy:     %s\n", label)
	}
	if spec.UpstreamProxy {
		printUpstreamStatus(os.Stdout, stateDir)
	}
	sessionsCtx, cancel := context.WithTimeout(ctx, listSessionsTimeout)
	defer cancel()
	if infos, err := vmSessions(sessionsCtx, ws); err != nil {
		fmt.Printf("Sessions:  unknown (%v)\n", err)
	} else {
		attached := 0
		for _, info := range infos {
			if info.Attached {
				attached++
			}
		}
		label := sessionsLabel(len(infos), attached)
		if len(infos) > 0 {
			label += fmt.Sprintf("; `jailoc sessions %s` lists them", ws.Name)
		}
		fmt.Printf("Sessions:  %s\n", label)
	}
	fmt.Printf("Config:    %s\n", configLabel(ws, *spec, configChangedSince(stateDir)))
	fmt.Printf("Data:      %s\n", shortenHome(stateDir, home))
	return nil
}

// stoppedLabel describes a stopped VM from its last supervisor state, nil
// when the VM never started.
func stoppedLabel(last *vm.State) string {
	switch {
	case last == nil:
		return "stopped (never started)"
	case last.Ready:
		// The supervisor clears Ready when it exits; it was killed.
		return fmt.Sprintf("stopped (supervisor pid %d exited unexpectedly)", last.PID)
	default:
		return "stopped since " + last.Updated.Local().Format(time.RFC3339)
	}
}

func formatUptime(d time.Duration) string {
	if d < time.Minute {
		return "less than a minute"
	}
	return strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
}

func resourcesLabel(spec vm.Spec) string {
	label := fmt.Sprintf("%d CPUs, %d MiB memory", spec.CPUs, spec.MemoryMiB)
	if spec.Docker {
		label += fmt.Sprintf(", %d GiB Docker disk", cmp.Or(spec.DiskSize, int64(vm.DefaultDiskSize))>>30)
	}
	return label
}

func sessionsLabel(sessions, attached int) string {
	if attached == 0 {
		return strconv.Itoa(sessions)
	}
	return fmt.Sprintf("%d (%d attached)", sessions, attached)
}

// configChangedSince reports whether the configuration file changed after
// the VM spec was last written by up, restart or reload.
func configChangedSince(stateDir string) bool {
	configInfo, err := os.Stat(config.ConfigPath())
	if err != nil {
		return false
	}
	specInfo, err := os.Stat(vm.SpecFile(stateDir))
	return err == nil && configInfo.ModTime().After(specInfo.ModTime())
}

// configLabel tells whether the running VM matches the configuration: the
// settings that need a restart, or a reload after any other change of the
// configuration file.
func configLabel(ws *workspace.Resolved, running vm.Spec, changed bool) string {
	if restart := statusRestartChanges(ws, running); len(restart) > 0 {
		return fmt.Sprintf("`jailoc restart %s` needed for %s; this ends running sessions", ws.Name, joinList(restart))
	}
	if changed {
		return fmt.Sprintf("changed since the VM started; `jailoc reload %s` applies it", ws.Name)
	}
	return "up to date"
}

// statusRestartChanges names the settings that differ between the running
// VM and the workspace and need a restart. Unlike restartOnlyChanges it
// reads nothing but the resolved workspace, so status changes nothing.
func statusRestartChanges(ws *workspace.Resolved, running vm.Spec) []string {
	var out []string
	var profile string
	var ephemeral bool
	if ws.AgentProfile != nil {
		profile, _ = ws.AgentProfile.Name()
		ephemeral = ws.AgentProfile.Ephemeral()
	}
	if running.Profile != profile || running.EphemeralProfile != ephemeral {
		out = append(out, "profile")
	}
	if running.CPUs != uint32(math.Ceil(ws.CPU)) {
		out = append(out, "cpu")
	}
	if mem, err := vmMemoryMiB(ws.Memory); err == nil && running.MemoryMiB != mem {
		out = append(out, "memory")
	}
	if size, err := vmDockerDiskSize(ws.DockerDisk); err == nil && running.Docker && ws.EnableDocker && cmp.Or(running.DiskSize, int64(vm.DefaultDiskSize)) != size {
		out = append(out, "docker_disk")
	}
	if size, err := vmStateDiskSize(ws.StateDisk); err == nil && running.StateDisk && cmp.Or(running.StateDiskSize, int64(vm.DefaultStateDiskSize)) != size {
		out = append(out, "state_disk")
	}
	if size, err := vmCacheDiskSize(ws.CacheDisk); err == nil && running.CacheDisk && cmp.Or(running.CacheDiskSize, int64(vm.DefaultCacheDiskSize)) != size {
		out = append(out, "cache_disk")
	}
	if running.Docker != ws.EnableDocker {
		out = append(out, "enable_docker")
	}
	out = append(out, tmpRestartChanges(effectiveTmp(running), workspaceTmp(ws))...)
	if running.Guest != nil && running.Guest.NoPrivilegeEscalation != ws.ProtectGit {
		out = append(out, "protect_git")
	}
	if running.Guest != nil && guestIPv6(running) != ws.IPv6 {
		out = append(out, "network.ipv6")
	}
	if running.Guest != nil {
		out = append(out, desktopRestartChanges(running.Guest.Desktop, guestDesktop(ws), running.ChromeVersion, ws.Desktop.ChromeVersion)...)
	}
	// A reload replaces the relay allowlist of a VM whose guest supports it.
	if running.Guest != nil && !proxyReloadable(running) {
		out = append(out, proxyChanges(ws, running.Guest)...)
	}
	// Specs written before jailoc ran other agents than OpenCode name none.
	agentChanged := cmp.Or(running.Agent, agent.Default) != ws.Agent.Name
	if agentChanged {
		out = append(out, "agent")
	}
	var runningTmpfs []string
	if running.Guest != nil {
		runningTmpfs = running.Guest.Tmpfs
	}
	if !agentChanged && !slices.Equal(runningTmpfs, ws.Agent.TmpfsDirs) {
		out = append(out, "tmpfs mounts")
	}
	if !guestCompatible(running) {
		out = append(out, "the upgraded jailoc guest")
	}
	return out
}

// workspaceStatus reports whether the workspace VM runs and, for a running
// VM, how many agent sessions it has and how many of them have a terminal
// attached.
func workspaceStatus(ctx context.Context, ws *workspace.Resolved) (running bool, sessions, attached int, err error) {
	st, err := runningVM(vmStateDir(ws.Name))
	if err != nil || st == nil {
		return false, 0, 0, err
	}
	infos, err := vmSessions(ctx, ws)
	if err != nil {
		return true, 0, 0, err
	}
	for _, info := range infos {
		if info.Attached {
			attached++
		}
	}
	return true, len(infos), attached, nil
}

// profileLabel describes where the agent of a workspace VM keeps its state.
func profileLabel(spec vm.Spec) string {
	switch {
	case spec.Profile != "":
		return spec.Profile
	case spec.EphemeralProfile:
		return "none (agent state is emptied on every start)"
	default:
		return "workspace"
	}
}

// upLogPath is the log of the last `jailoc up` of a workspace: its steps with
// their durations, including the image builds.
func upLogPath(stateDir string) string { return filepath.Join(stateDir, "up.log") }

// teeUpLog writes the log records of this `jailoc up` to the workspace's
// up.log too, until the returned function is called.
func teeUpLog(stateDir string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create vm state dir: %w", err)
	}
	f, err := os.OpenFile(upLogPath(stateDir), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return nil, fmt.Errorf("open up log: %w", err)
	}
	restore := logging.Tee(f)
	return func() {
		restore()
		_ = f.Close()
	}, nil
}

// logsVM prints the log of the last `jailoc up`, the log of the image builder
// supervisor, the workspace supervisor log and the guest console log. follow
// keeps printing what is added to all of them, so that it shows a running
// `jailoc up` from its image build to the VM boot, and the next start after
// it. Builder lines carry a prefix: the shared builder serves every
// workspace, so its log is no proof that this one started.
func logsVM(ctx context.Context, ws *workspace.Resolved, follow bool, w io.Writer) error {
	stateDir := vmStateDir(ws.Name)
	consolePaths := vm.ConsoleLogPaths(stateDir)
	hasConsole := false
	for _, p := range consolePaths {
		if fileExists(p) {
			hasConsole = true
			break
		}
	}
	builderPrefix := "[shared builder] "
	if ws.IsolatedBuild {
		builderPrefix = "[builder] "
	}
	builderLog := filepath.Join(builderStateDir(ws), "supervisor.log")
	hasIsolatedBuilderLog := ws.IsolatedBuild && fileExists(builderLog)
	if !hasConsole && !fileExists(upLogPath(stateDir)) && !hasIsolatedBuilderLog {
		return fmt.Errorf("workspace %q has no VM logs; start it with 'jailoc up'", ws.Name)
	}
	upTail := &logTail{path: upLogPath(stateDir)}
	builderTail := &logTail{path: builderLog, prefix: builderPrefix}
	supTail := &logTail{path: filepath.Join(stateDir, "supervisor.log")}
	conTail := &logTail{path: consolePaths[len(consolePaths)-1], backups: consolePaths[:len(consolePaths)-1]}
	tails := []*logTail{upTail, builderTail, supTail, conTail}
	defer func() {
		for _, t := range tails {
			t.close()
		}
	}()
	for {
		for _, t := range tails {
			if err := t.copy(w); err != nil {
				return err
			}
		}
		if !follow || !waitLogs(ctx) {
			return nil
		}
	}
}

// logTail prints what is added to a log file. It starts from the beginning
// again when the file is replaced or truncated, as the next `jailoc up` and
// VM start do with theirs. backups lists the files path rotates into, oldest
// first: they are printed before the first read of path, and the ones newer
// than the open file after each rotation. A non-empty prefix starts each
// printed line; the writer passed to copy must stay the same then.
type logTail struct {
	path    string
	backups []string
	prefix  string
	pw      *prefixWriter
	started bool
	f       *os.File
	off     int64
}

// copy prints what was added to the file since the last copy; a missing
// file has nothing to print yet.
func (t *logTail) copy(w io.Writer) error {
	if t.prefix != "" {
		if t.pw == nil {
			t.pw = &prefixWriter{w: w, prefix: t.prefix}
		}
		w = t.pw
	}
	if !t.started {
		t.started = true
		if err := printFiles(w, t.backups); err != nil {
			return err
		}
	}
	if t.f != nil {
		// Drain anything appended to the open descriptor before checking
		// whether t.path was rotated to a new file.
		n, err := io.Copy(w, t.f)
		t.off += n
		if err != nil {
			return fmt.Errorf("read %s: %w", t.path, err)
		}
	}
	fi, err := os.Stat(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", t.path, err)
	}
	if t.f != nil {
		cur, err := t.f.Stat()
		switch {
		case err != nil, os.SameFile(cur, fi) && fi.Size() < t.off:
			t.close()
		case !os.SameFile(cur, fi):
			// The open file was rotated away: print the backups newer than
			// it, which a single poll misses when the log rotates twice.
			t.close()
			if err := printFiles(w, t.backups[t.backupIndex(cur)+1:]); err != nil {
				return err
			}
		}
	}
	if t.f == nil {
		f, err := os.Open(t.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("open %s: %w", t.path, err)
		}
		t.f, t.off = f, 0
		if t.pw != nil {
			// The log started afresh: do not continue a line of the old one.
			if err := t.pw.endLine(); err != nil {
				return err
			}
		}
	}
	n, err := io.Copy(w, t.f)
	t.off += n
	if err != nil {
		return fmt.Errorf("read %s: %w", t.path, err)
	}
	return nil
}

func (t *logTail) close() {
	if t.f != nil {
		_ = t.f.Close()
		t.f = nil
	}
}

// backupIndex returns the index in t.backups of the file fi, or -1 when it is
// not one of them (it was rotated out, or removed at the next VM start).
func (t *logTail) backupIndex(fi os.FileInfo) int {
	for i, p := range t.backups {
		if bi, err := os.Stat(p); err == nil && os.SameFile(bi, fi) {
			return i
		}
	}
	return -1
}

// prefixWriter starts each line written through it with prefix, also when a
// line arrives in several writes. It holds no data back: only whether the
// current line already has its prefix.
type prefixWriter struct {
	w       io.Writer
	prefix  string
	midLine bool
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	written := 0
	for len(b) > 0 {
		if !p.midLine {
			if _, err := io.WriteString(p.w, p.prefix); err != nil {
				return written, err
			}
			p.midLine = true
		}
		line := b
		end := slices.Index(b, '\n')
		if end >= 0 {
			line = b[:end+1]
		}
		n, err := p.w.Write(line)
		written += n
		if err != nil {
			return written, err
		}
		if end >= 0 {
			p.midLine = false
		}
		b = b[len(line):]
	}
	return written, nil
}

// endLine terminates a line that was left unfinished.
func (p *prefixWriter) endLine() error {
	if !p.midLine {
		return nil
	}
	p.midLine = false
	_, err := io.WriteString(p.w, "\n")
	return err
}

// printFiles prints the files in paths in order, skipping missing ones.
func printFiles(w io.Writer, paths []string) error {
	for _, p := range paths {
		data, err := os.ReadFile(p) //nolint:gosec // G304: jailoc-owned state path
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	return nil
}

// waitLogs waits for followed logs to grow and reports false once ctx is
// done.
func waitLogs(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(500 * time.Millisecond):
		return true
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// restartVMIfRunning restarts a running workspace VM so configuration
// changes (e.g. new paths) take effect.
func restartVMIfRunning(ctx context.Context, ws *workspace.Resolved) error {
	if st, err := runningVM(vmStateDir(ws.Name)); err != nil || st == nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("reload config for restart: %w", err)
	}
	ws2, err := workspace.Resolve(cfg, ws.Name)
	if err != nil {
		return fmt.Errorf("re-resolve workspace for restart: %w", err)
	}
	// Fail before stopping, so an invalid secret source does not leave the
	// workspace down.
	if err := validateSecretSources(ws2); err != nil {
		return fmt.Errorf("validate secrets for workspace %q: %w", ws2.Name, err)
	}
	if err := downVM(ctx, ws, false); err != nil {
		return err
	}
	return runUpVM(ctx, cfg, ws2)
}

// dockerdPaths are where images install dockerd.
var dockerdPaths = []string{"usr/local/bin/dockerd", "usr/bin/dockerd", "usr/sbin/dockerd", "bin/dockerd"}

// configureVMDocker enables the Docker daemon of the workspace VM when
// enable_docker is on; the image must ship dockerd.
func configureVMDocker(ws *workspace.Resolved, spec *vm.Spec) error {
	if !ws.EnableDocker {
		return nil
	}
	has, err := vm.ImageHasFile(spec.ImageCache, spec.Image, dockerdPaths...)
	if err != nil {
		return fmt.Errorf("workspace %q: %w", ws.Name, err)
	}
	if !has {
		return fmt.Errorf("workspace %q: enable_docker is on, but the workspace image has no dockerd; install Docker in the image or set enable_docker = false", ws.Name)
	}
	spec.Docker = true
	spec.Guest.Docker = &guest.Docker{Disk: guest.DockerDisk}
	return nil
}

// desktopFile is a program the guest needs to run the desktop, by the name
// that error messages use and the image paths that satisfy it.
type desktopFile struct {
	name  string
	paths []string
}

// desktopFiles are the programs of the desktop: what jailoc's desktop layer
// installs.
var desktopFiles = []desktopFile{
	{"Xvfb", []string{"usr/bin/Xvfb", "usr/local/bin/Xvfb", "bin/Xvfb"}},
	{"openbox", []string{"usr/bin/openbox", "usr/local/bin/openbox", "bin/openbox"}},
	{"dbus-run-session", []string{"usr/bin/dbus-run-session", "usr/local/bin/dbus-run-session", "bin/dbus-run-session"}},
	{"xterm", []string{"usr/bin/xterm", "usr/local/bin/xterm", "bin/xterm"}},
	// Selkies' package links /usr/bin/selkies to /opt/selkies/bin/selkies,
	// so the lookup finds the program only while that link resolves in the
	// image. Its web client sits under a Python-version-specific path that
	// the guest's readiness check covers instead.
	{"selkies", []string{"usr/bin/selkies", "usr/local/bin/selkies", "bin/selkies"}},
}

// chromeFile is the Chrome the guest runs with desktop.chrome, from the
// package google-chrome-stable.
var chromeFile = desktopFile{"google-chrome", []string{strings.TrimPrefix(guest.ChromeBinary, "/")}}

// missingDesktopFiles returns the names of the desktopFiles, and chromeFile
// when chrome is set, that has, which reports whether the image holds any of
// the given paths, does not find.
func missingDesktopFiles(chrome bool, has func(paths ...string) (bool, error)) ([]string, error) {
	files := desktopFiles
	if chrome {
		files = append(slices.Clip(files), chromeFile)
	}
	var missing []string
	for _, f := range files {
		found, err := has(f.paths...)
		if err != nil {
			return nil, fmt.Errorf("look for %s: %w", f.name, err)
		}
		if !found {
			missing = append(missing, f.name)
		}
	}
	return missing, nil
}

// desktopImageError is the error for a workspace image that lacks the
// desktop files, or nil when none is missing.
func desktopImageError(workspace string, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	const chromeInstall = "google-chrome-stable from Google's apt repository (https://www.google.com/linuxrepositories/)"
	if slices.Equal(missing, []string{chromeFile.name}) {
		return fmt.Errorf("workspace %q: desktop.chrome is on, but the workspace image has no %s; "+
			"jailoc adds Chrome only to images it builds (leave image unset or use a dockerfile), "+
			"so an explicit image must already contain it: install %s, or set desktop.chrome = false",
			workspace, guest.ChromeBinary, chromeInstall)
	}
	install := "install xvfb, openbox, dbus-x11 and xterm (apt-get install) " +
		"and the Selkies .deb package for its distribution from https://github.com/selkies-project/selkies/releases"
	if slices.Contains(missing, chromeFile.name) {
		install += ", and " + chromeInstall
	}
	return fmt.Errorf("workspace %q: desktop.enable is on, but the workspace image has no %s; "+
		"jailoc adds the desktop only to images it builds (leave image unset or use a dockerfile), "+
		"so an explicit image must already contain it: %s, or set desktop.enable = false",
		workspace, strings.Join(missing, ", "), install)
}

// guestDesktop is the guest's desktop configuration of ws, nil without a
// desktop.
func guestDesktop(ws *workspace.Resolved) *guest.Desktop {
	if !ws.Desktop.Enable {
		return nil
	}
	return &guest.Desktop{Chrome: ws.Desktop.Chrome}
}

// configureVMDesktop checks that the workspace image ships the desktop, and
// Chrome with desktop.chrome, when desktop.enable is on. Images jailoc builds
// get the desktop and Chrome layers; an explicit image is used as it is and
// must bring its own. workspaceSpec already asks the guest to run the
// desktop.
func configureVMDesktop(ws *workspace.Resolved, spec *vm.Spec) error {
	if !ws.Desktop.Enable {
		return nil
	}
	missing, err := missingDesktopFiles(ws.Desktop.Chrome, func(paths ...string) (bool, error) {
		return vm.ImageHasFile(spec.ImageCache, spec.Image, paths...)
	})
	if err != nil {
		return fmt.Errorf("workspace %q: %w", ws.Name, err)
	}
	return desktopImageError(ws.Name, missing)
}

// proxyRelayPorts returns the unique guest ports of routes in ascending order:
// the allowlist of the guest's proxy relay.
func proxyRelayPorts(routes []workspace.ProxyRoute) []uint16 {
	var ports []uint16
	for _, r := range routes {
		ports = append(ports, uint16(r.Port)) //nolint:gosec // G115: validated to 1-65535
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

// guestProxyPorts returns the proxy relay allowlist of g, in ascending order.
func guestProxyPorts(g *guest.Config) []uint16 {
	if g == nil || g.ProxyRelay == nil {
		return nil
	}
	return slices.Compact(slices.Sorted(slices.Values(g.ProxyRelay.Ports)))
}

// liveProxyRoutes returns the routes a running guest serves: those of the
// configuration, with the desktop route following the desktop the guest
// runs, not the configured one, because only a restart toggles the desktop.
// A reload puts only these routes on the relay allowlist.
func liveProxyRoutes(routes []workspace.ProxyRoute, desktopRunning bool) []workspace.ProxyRoute {
	live := slices.DeleteFunc(slices.Clone(routes), func(r workspace.ProxyRoute) bool {
		return r.Name == config.DesktopRouteName
	})
	if desktopRunning {
		live = append(live, workspace.ProxyRoute{Name: config.DesktopRouteName, Port: config.DesktopWebPort})
	}
	return live
}

func vmForwards(ports []config.PortForward) []vm.Forward {
	out := make([]vm.Forward, 0, len(ports))
	for _, p := range ports {
		out = append(out, vm.Forward{HostPort: p.Host, GuestPort: p.Guest})
	}
	return out
}

// defaultAgentID is the agent's UID and GID inside workspace VMs.
const defaultAgentID = 1000

// hostIDMap returns the host user to map inside the workspace VM. On Linux,
// libkrun's virtio-fs shows the real host owner of every shared file and of
// the VM root filesystem, so the guest mounts them idmapped: the host user
// appears as root in the root filesystem and as the agent in shared
// directories. macOS presents files as owned by whoever accesses them and
// needs no mapping; a root host needs none either.
func hostIDMap() *guest.IDMap {
	if runtime.GOOS != "linux" || os.Getuid() == 0 || os.Getgid() == 0 {
		return nil
	}
	return &guest.IDMap{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())} //nolint:gosec // G115: Unix IDs are non-negative and fit in uint32
}

// guestServices converts the configured services of a workspace into those
// of its guest configuration.
func guestServices(services []config.Service) []guest.Service {
	if len(services) == 0 {
		return nil
	}
	out := make([]guest.Service, 0, len(services))
	for _, s := range services {
		out = append(out, guest.Service{Name: s.Name, Argv: slices.Clone(s.Command)})
	}
	return out
}
