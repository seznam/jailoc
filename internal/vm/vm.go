// Package vm runs jailoc's go-microvm/libkrun guests. Every VM's only
// network path is a jailoc network broker. Two kinds exist:
//
//   - builder: a pinned docker:dind guest whose dockerd, reached through a
//     broker-forwarded unix socket, builds workspace images; Docker state
//     lives on a virtio-blk data disk;
//   - workspace: the built workspace image booted as the root file system,
//     with jailoc-guest as init and an SSH server for agent sessions.
package vm

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/seznam/jailoc/internal/brokerproc"
	"github.com/seznam/jailoc/internal/guest"
	microvm "github.com/stacklok/go-microvm"
	"github.com/stacklok/go-microvm/hypervisor/libkrun"
	"github.com/stacklok/go-microvm/image"
	propnet "github.com/stacklok/go-microvm/net"
	"github.com/stacklok/go-microvm/runner"
	"go.opentelemetry.io/otel"
)

// Guest network served by the broker. Every workspace has its own broker and
// userspace stack, so all of them use the same addresses.
const (
	Subnet     = "192.168.127.0/24"
	Gateway    = "192.168.127.1"
	GuestIP    = "192.168.127.2"
	DockerPort = 2375
	agentGID   = 1000

	// DefaultImage is the guest image: Alpine with dockerd (docker:29-dind,
	// pinned by its multi-platform index digest).
	DefaultImage = "docker@sha256:9e79b879b177fbd72c34376a3dd3d91747da5db49e1f560f76aea59561471977"
	// DefaultDiskSize is the sparse data disk holding /var/lib/docker.
	DefaultDiskSize = 20 << 30
	// DefaultStateDiskSize is the sparse persistent agent state disk.
	DefaultStateDiskSize = 10 << 30
	// DefaultCacheDiskSize is the sparse persistent ~/.cache disk.
	DefaultCacheDiskSize = 20 << 30

	// maxSocketPath is the shortest sun_path limit of the supported hosts
	// (macOS: 104 bytes including the terminating NUL).
	maxSocketPath = 103
)

//go:embed init.sh
var initScript string

// VM kinds.
const (
	KindBuilder   = "builder"
	KindWorkspace = "workspace"
)

// Share is a host directory mounted in the guest at GuestPath, or at the
// host path when GuestPath is empty.
type Share struct {
	HostPath  string `json:"host_path"`
	GuestPath string `json:"guest_path,omitempty"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

func (s Share) guestPath() string {
	if s.GuestPath != "" {
		return s.GuestPath
	}
	return s.HostPath
}

// Forward publishes a guest TCP port on a host loopback port.
type Forward struct {
	HostPort  int `json:"host_port"`
	GuestPort int `json:"guest_port"`
}

// Spec describes one workspace VM. jailoc writes it to the state directory
// and the supervisor process reads it back.
type Spec struct {
	Kind       string          `json:"kind"`
	Workspace  string          `json:"workspace"`
	StateDir   string          `json:"state_dir"`
	Image      string          `json:"image"`
	CPUs       uint32          `json:"cpus"`
	MemoryMiB  uint32          `json:"memory_mib"`
	DiskSize   int64           `json:"disk_size"`
	Shares     []Share         `json:"shares"`
	Forwards   []Forward       `json:"forwards,omitempty"`
	Policy     json.RawMessage `json:"policy"`
	RunnerPath string          `json:"runner_path,omitempty"`
	LibDir     string          `json:"lib_dir,omitempty"`
	ImageCache string          `json:"image_cache,omitempty"`
	// Broker is the command that runs the network broker, e.g. the jailoc
	// executable followed by "netbroker".
	Broker []string `json:"broker"`
	// GuestBinary is the host path of jailoc-guest (workspace VMs).
	GuestBinary string `json:"guest_binary,omitempty"`
	// GuestProtocol is the guest.Protocol of the jailoc that booted the VM;
	// zero in specs written before jailoc recorded it.
	GuestProtocol int `json:"guest_protocol,omitempty"`
	// BrokerPolicy is the netbroker.PolicyVersion of the jailoc that started
	// the network broker; zero in specs written before jailoc recorded it.
	BrokerPolicy int `json:"broker_policy,omitempty"`
	// Agent is the agent harness of a workspace VM; empty in specs written
	// before jailoc ran other agents than OpenCode.
	Agent string `json:"agent,omitempty"`
	// Profile is the named agent profile whose state directories the
	// workspace VM shares; EphemeralProfile marks agent state that starts
	// empty with every VM. Neither is set for per-workspace state.
	Profile          string `json:"profile,omitempty"`
	EphemeralProfile bool   `json:"ephemeral_profile,omitempty"`
	// Guest is the guest configuration (workspace VMs); the supervisor
	// fills in the authorized key.
	Guest *guest.Config `json:"guest,omitempty"`
	// Docker attaches a persistent data disk for the Docker daemon of a
	// workspace VM (the builder always has one).
	Docker bool `json:"docker,omitempty"`
	// StateDisk attaches a persistent agent state disk (state.img) to a
	// workspace VM; StateDiskSize is its size in bytes, zero for
	// DefaultStateDiskSize.
	StateDisk     bool  `json:"state_disk,omitempty"`
	StateDiskSize int64 `json:"state_disk_size,omitempty"`
	// CacheDisk attaches a persistent ~/.cache disk (cache.img) to a
	// workspace VM; CacheDiskSize is its size in bytes, zero for
	// DefaultCacheDiskSize.
	CacheDisk     bool  `json:"cache_disk,omitempty"`
	CacheDiskSize int64 `json:"cache_disk_size,omitempty"`
	// DesktopFrames attaches the DAX-mapped desktop frames share
	// (DesktopFramesDir) to a desktop workspace VM; false in specs written
	// before jailoc attached it, so their share limit stays as booted.
	DesktopFrames bool `json:"desktop_frames,omitempty"`
	// TmpDiskSize is the size in bytes of the sparse disk behind a
	// disk-backed /tmp (Guest.Tmp.Storage "disk"); jailoc creates it fresh
	// for every boot. Zero falls back to Guest.Tmp.SizeBytes.
	TmpDiskSize int64 `json:"tmp_disk_size,omitempty"`
	// SSHAgent is the host SSH agent socket relayed into a workspace VM.
	SSHAgent string `json:"ssh_agent,omitempty"`
	// GPGAgent is the host gpg-agent extra socket relayed into a workspace VM.
	GPGAgent string `json:"gpg_agent,omitempty"`
	// HostServices are host loopback ports and unix sockets the broker
	// relays to a workspace VM's gateway (host_ports).
	HostServices []HostService `json:"host_services,omitempty"`
	// CABundle is a host PEM file the builder's Docker daemon trusts in
	// addition to the image's CA certificates. For a workspace VM with
	// UpstreamProxy it is the base of the composed GuestUpstreamBundle.
	CABundle string `json:"ca_bundle,omitempty"`
	// CABundleDigest is the SHA-256 hex digest of CABundle for builder VMs, so a content change at the same path restarts the builder.
	CABundleDigest string `json:"ca_bundle_digest,omitempty"`
	// BuildCA records the external CA bundle state ("none" or "sha256:<hex>") the workspace image was built with, or "" when jailoc did not build the image.
	BuildCA string `json:"build_ca,omitempty"`
	// ChromeVersion is the desktop.chrome_version a workspace VM with the
	// desktop Chrome booted with; empty without Chrome. Only a restart
	// changes it.
	ChromeVersion string `json:"chrome_version,omitempty"`
	// UpstreamProxy routes the VM's egress through an upstream proxy that
	// the broker reaches with host-side credentials. The broker publishes
	// the proxy's public CA in UpstreamCAFile; a workspace VM trusts it
	// through GuestUpstreamBundle, the builder through its boot bundle.
	UpstreamProxy bool `json:"upstream_proxy,omitempty"`
	// ReloadUpstreamCA composes GuestUpstreamBundle from the current spec
	// (ComposeGuestCABundle) and makes the running guest reload its CA
	// bundle. The supervisor of a workspace VM calls it whenever the broker
	// reports a new upstream CA after the guest is ready, and cancels ctx
	// when the VM stops; it must return once ctx ends. Builders ignore it.
	ReloadUpstreamCA func(ctx context.Context) error `json:"-"`
	// Log receives lifecycle messages and the broker's output.
	Log io.Writer `json:"-"`
	// StartLock is the inherited start lock of the workspace; Run closes it
	// when it publishes the ready state or fails, whichever comes first.
	StartLock *os.File `json:"-"`
}

// HostService relays guest connections to the gateway's GuestPort to the
// host loopback address TCP or the host unix socket Path.
type HostService struct {
	GuestPort uint16 `json:"guest_port"`
	TCP       string `json:"tcp,omitempty"`
	Path      string `json:"path,omitempty"`
}

// SpecFile is where jailoc stores the spec of the workspace's VM.
func SpecFile(stateDir string) string { return filepath.Join(stateDir, "spec.json") }

// WriteSpec stores spec in its state directory atomically so readers never
// observe an empty or partially written file.
func WriteSpec(spec Spec) error {
	if err := os.MkdirAll(spec.StateDir, 0o700); err != nil {
		return fmt.Errorf("create vm state dir: %w", err)
	}
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return fmt.Errorf("encode vm spec: %w", err)
	}
	tmp, err := os.CreateTemp(spec.StateDir, ".spec-*.json")
	if err != nil {
		return fmt.Errorf("create temporary vm spec: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write vm spec: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write vm spec: %w", err)
	}
	if err := os.Rename(tmp.Name(), SpecFile(spec.StateDir)); err != nil {
		return fmt.Errorf("replace vm spec: %w", err)
	}
	return nil
}

// ReadSpec loads the spec stored in stateDir.
func ReadSpec(stateDir string) (*Spec, error) {
	data, err := os.ReadFile(SpecFile(stateDir)) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return nil, err
	}
	var spec Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("parse vm spec: %w", err)
	}
	return &spec, nil
}

// Paths of the files a VM keeps in its state directory.
func StateFile(stateDir string) string      { return filepath.Join(stateDir, "state.json") }
func DockerSocket(stateDir string) string   { return filepath.Join(stateDir, "docker.sock") }
func SSHSocket(stateDir string) string      { return filepath.Join(stateDir, "ssh.sock") }
func nicSocket(stateDir string) string      { return filepath.Join(stateDir, "nic.sock") }
func DockerDiskPath(stateDir string) string { return filepath.Join(stateDir, "docker.img") }

// OAuthSocket is the private socket where a workspace's network broker serves
// the live OAuth authorization links (GET /pending).
func OAuthSocket(stateDir string) string { return filepath.Join(stateDir, "oauth.sock") }

// State is written by the supervisor and read by jailoc commands.
type State struct {
	PID          int       `json:"pid"`
	BrokerPID    int       `json:"broker_pid,omitempty"`
	DockerSocket string    `json:"docker_socket,omitempty"`
	SSHSocket    string    `json:"ssh_socket,omitempty"`
	Ready        bool      `json:"ready"`
	Error        string    `json:"error,omitempty"`
	Updated      time.Time `json:"updated"`
	// Identity tells the supervisor from a later process with the same PID
	// (processIdentity). Empty in states of older supervisors.
	Identity string `json:"identity,omitempty"`
}

// ReadState returns the supervisor state, or os.ErrNotExist.
func ReadState(stateDir string) (*State, error) {
	data, err := os.ReadFile(StateFile(stateDir)) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse vm state: %w", err)
	}
	return &st, nil
}

func writeState(stateDir string, st State) error {
	st.Updated = time.Now().UTC()
	data, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode vm state: %w", err)
	}
	tmp := StateFile(stateDir) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write vm state: %w", err)
	}
	if err := os.Rename(tmp, StateFile(stateDir)); err != nil {
		return fmt.Errorf("write vm state: %w", err)
	}
	return nil
}

// Run starts the broker and the VM, waits until the guest is ready (the
// builder's dockerd answers on the Docker socket, the workspace's SSH server
// completes a handshake), and then supervises both until ctx is cancelled or
// either side exits. The state file tracks progress for other processes.
func Run(ctx context.Context, spec Spec) (err error) {
	logf := func(format string, args ...any) {
		if spec.Log != nil {
			_, _ = fmt.Fprintf(spec.Log, "%s "+format+"\n", append([]any{time.Now().UTC().Format(time.RFC3339)}, args...)...)
		}
	}
	start := time.Now()
	step := func() time.Duration {
		d := time.Since(start).Round(time.Millisecond)
		start = time.Now()
		return d
	}
	otel.SetTracerProvider(stepTracer{})
	releaseStart := func() {
		if spec.StartLock != nil {
			_ = spec.StartLock.Close() // closing the descriptor releases the flock
			spec.StartLock = nil
		}
	}
	defer releaseStart()
	workspace := spec.Kind == KindWorkspace
	st := State{PID: os.Getpid()}
	if id, idErr := processIdentity(st.PID); idErr != nil {
		// The state stays a legacy record: its PID alone decides liveness.
		logf("supervisor identity unavailable: %v", idErr)
	} else {
		st.Identity = id
	}
	sockets := supervisorSockets(spec)
	if workspace {
		st.SSHSocket = SSHSocket(spec.StateDir)
	} else {
		st.DockerSocket = DockerSocket(spec.StateDir)
	}
	defer func() {
		st.Ready = false
		if err != nil {
			st.Error = err.Error()
			logf("vm stopped: %v", err)
		}
		_ = writeState(spec.StateDir, st)
	}()

	if err := os.MkdirAll(spec.StateDir, 0o700); err != nil {
		return fmt.Errorf("create vm state dir: %w", err)
	}
	// The console of the previous boot is evidence of that boot only; drop it
	// before anything of this attempt can fail, so a host failure is not
	// diagnosed from a stale guest console.
	if err := ResetConsoleLogs(spec.StateDir); err != nil {
		return err
	}
	if spec.ImageCache != "" {
		if err := privateCacheDir(spec.ImageCache); err != nil {
			return err
		}
	}
	if err := writeState(spec.StateDir, st); err != nil {
		return err
	}
	for _, p := range sockets {
		if len(p) > maxSocketPath {
			return fmt.Errorf("socket path %q is longer than %d bytes", p, maxSocketPath)
		}
	}
	if !workspace || spec.Docker {
		if err := ensureDisk(DockerDiskPath(spec.StateDir), diskSize(spec), diskSetting(spec)); err != nil {
			return err
		}
	}
	if workspace && spec.StateDisk {
		if err := ensureDisk(StateDiskPath(spec.StateDir), stateDiskSize(spec), "state_disk"); err != nil {
			return err
		}
	}
	if workspace && spec.CacheDisk {
		if err := ensureDisk(CacheDiskPath(spec.StateDir), cacheDiskSize(spec), "cache_disk"); err != nil {
			return err
		}
	}
	// The tmp disk is scratch space of this VM lifetime: fresh and exclusive
	// before boot, removed once the runner has exited on every path out.
	releaseTmp, err := prepareWorkspaceTmp(spec, logf, hostFreeBytes)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := releaseTmp(); rerr != nil {
			logf("%v", rerr)
		}
	}()
	var guestFiles map[string]fileContent
	var imgDir string
	var img imageManifest
	if workspace {
		if imgDir, img, err = readImage(spec.ImageCache, spec.Image); err != nil {
			return err
		}
		if guestFiles, err = prepareGuest(spec, img.Layers); err != nil {
			return err
		}
	}
	if err := resetControl(spec.StateDir); err != nil {
		return err
	}
	policyPath := PolicyFile(spec.StateDir)
	if err := WritePolicy(spec); err != nil {
		return fmt.Errorf("write broker policy: %w", err)
	}

	if err := WriteBrokerRuntime(spec); err != nil {
		return err
	}
	if err := resetUpstreamFiles(spec.StateDir); err != nil {
		return err
	}
	bp, err := startBroker(ctx, spec, policyPath)
	if err != nil {
		return err
	}
	st.BrokerPID = bp.PID()
	logf("broker ready pid=%d after %s", bp.PID(), step())
	startupGrace := brokerStartupGrace(spec)
	if err := prepareUpstreamBoot(spec, bp.UpstreamCAChanged()); err != nil {
		_ = bp.Stop(startupGrace)
		return err
	}

	redactor := newConsoleRedactor(nil)
	if workspace {
		stopConsoleSock, err := startConsoleSecretServer(spec.StateDir, redactor)
		if err != nil {
			_ = bp.Stop(startupGrace)
			return err
		}
		defer stopConsoleSock()
	}

	var opts []microvm.Option
	if workspace {
		opts = workspaceOptions(spec, guestFiles, imgDir, img.Env, redactor)
	} else {
		if opts, err = builderOptions(spec, redactor); err != nil {
			_ = bp.Stop(startupGrace)
			return err
		}
	}
	vm, err := microvm.Run(ctx, imageRef(spec), opts...)
	if err != nil {
		_ = bp.Stop(startupGrace)
		return fmt.Errorf("start vm: %w", err)
	}
	logf("vm started after %s", step())
	stopBoth := func() {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = vm.Stop(sctx)
		_ = bp.Stop(startupGrace)
	}
	handle := vmHandle{vm: vm, stateDir: spec.StateDir, nicDown: bp.NICDown()}
	// Fail startup as soon as the VM, its broker or its NIC is lost; the
	// waits below would otherwise run into their timeouts.
	mctx, stopWatch := monitorStartup(ctx, startupWatch{BrokerDone: bp.Done(), NICDown: bp.NICDown(), Alive: handle.Alive})
	phase := "VM NIC"
	err = bp.WaitNIC(mctx, 30*time.Second)
	if err == nil {
		switch {
		case workspace:
			phase = "guest ssh"
			err = waitSSH(mctx, spec.StateDir, 2*time.Minute)
		default:
			phase = "guest docker"
			err = waitDocker(mctx, st.DockerSocket, 3*time.Minute)
		}
	}
	stopWatch()
	if err = startupError(ctx, mctx, phase, err, filepath.Join(spec.StateDir, "microvm", "console.log")); err != nil {
		stopBoth()
		return err
	}
	st.Ready = true
	if err := writeState(spec.StateDir, st); err != nil {
		stopBoth()
		return err
	}
	releaseStart()
	logf("%s ready after %s", spec.Kind, step())

	// CA changes the broker reports from now on reach the running guest;
	// the reload loop ends with the supervision.
	wctx, stopReloads := context.WithCancel(ctx)
	var reloads sync.WaitGroup
	if workspace && spec.ReloadUpstreamCA != nil {
		reloads.Go(func() { watchUpstreamCA(wctx, bp.UpstreamCAChanged(), spec.ReloadUpstreamCA, logf) })
	}
	out := brokerproc.Supervise(ctx, bp, handle, 500*time.Millisecond, stopGrace)
	stopReloads()
	reloads.Wait()
	logf("supervise %s", out.Reason)
	if out.Reason == "shutdown" {
		return nil
	}
	return fmt.Errorf("%s vm stopped: %s", spec.Kind, out.Reason)
}

func imageRef(spec Spec) string {
	if spec.Image != "" {
		return spec.Image
	}
	return DefaultImage
}

// proxyRelayEnabled reports whether the guest serves the proxy relay, whose
// private host socket the broker then publishes. The relay may have an empty
// allowlist; the broker arguments are fixed at boot, so the socket exists for
// the routes a reload adds later.
func proxyRelayEnabled(spec Spec) bool {
	return spec.Kind == KindWorkspace && spec.Guest != nil && spec.Guest.ProxyRelay != nil
}

// supervisorSockets lists the unix sockets the VM creates in its state
// directory, whose paths must fit sun_path.
func supervisorSockets(spec Spec) []string {
	sockets := []string{nicSocket(spec.StateDir)}
	if spec.Kind == KindWorkspace {
		sockets = append(sockets, SSHSocket(spec.StateDir), consoleSocket(spec.StateDir), OAuthSocket(spec.StateDir))
	} else {
		sockets = append(sockets, DockerSocket(spec.StateDir))
	}
	if proxyRelayEnabled(spec) {
		sockets = append(sockets, ProxySocket(spec.StateDir))
	}
	return sockets
}

// brokerArgs are the command line arguments of the network broker process.
func brokerArgs(spec Spec, policyPath string) []string {
	args := append(append([]string{}, spec.Broker[1:]...),
		"-socket", nicSocket(spec.StateDir),
		"-policy", policyPath,
		"-runtime", BrokerRuntimeFile(spec.StateDir),
		"-subnet", Subnet, "-gateway", Gateway, "-guest", GuestIP,
		"-log", TrafficLog(spec.StateDir),
		"-mtu", strconv.Itoa(guest.MTU),
		// The policy decides whether the upstream proxy is used; the files
		// are fixed at boot so a reload can turn it on.
		"-upstream-state", UpstreamStatusFile(spec.StateDir),
		"-upstream-ca", UpstreamCAFile(spec.StateDir),
	)
	if spec.Kind == KindWorkspace {
		args = append(args,
			"-forward-unix", SSHSocket(spec.StateDir)+"="+strconv.Itoa(guest.SSHPort),
			"-loopback-relay-port", strconv.Itoa(guest.LoopbackRelayPort),
			"-oauth-callback-port", strconv.Itoa(guest.OAuthCallbackPort),
			"-oauth-socket", OAuthSocket(spec.StateDir),
		)
		// OAuth callbacks relay host requests into the guest; the desktop's
		// ports serve only the VM.
		if d := spec.Guest; d != nil && d.Desktop != nil {
			args = append(args, "-oauth-reserved-port", strconv.Itoa(guest.DesktopPort))
			if d.Desktop.Chrome {
				args = append(args, "-oauth-reserved-port", strconv.Itoa(guest.ChromeCDPPort))
			}
		}
	} else {
		args = append(args, "-forward-unix", DockerSocket(spec.StateDir)+"="+strconv.Itoa(DockerPort))
	}
	if proxyRelayEnabled(spec) {
		args = append(args, "-forward-unix", ProxySocket(spec.StateDir)+"="+strconv.Itoa(guest.ProxyRelayPort))
	}
	return args
}

func startBroker(ctx context.Context, spec Spec, policyPath string) (*brokerproc.Process, error) {
	if len(spec.Broker) == 0 {
		return nil, errors.New("no broker command")
	}
	args := brokerArgs(spec, policyPath)
	o := brokerproc.Options{
		Binary: spec.Broker[0], Args: args, ReadyTimeout: brokerReadyTimeout(spec),
		Stdout: spec.Log, Stderr: spec.Log,
	}
	if spec.UpstreamProxy {
		// A broker that does not become ready may be running the
		// credential helper; give it time to stop the helper.
		o.StopGrace = brokerStartupGrace(spec)
	}
	bp, err := brokerproc.Start(ctx, o)
	if err != nil {
		return nil, fmt.Errorf("start network broker: %w", err)
	}
	return bp, nil
}

// commonOptions are shared by both VM kinds.
func commonOptions(spec Spec, redactor *consoleRedactor) []microvm.Option {
	// Name the runner process after the VM (jailoc-<workspace>,
	// jailoc-builder) so ps tells VMs apart.
	backend := []libkrun.Option{libkrun.WithProcessName("jailoc-" + spec.Workspace)}
	if spec.RunnerPath != "" {
		backend = append(backend, libkrun.WithRunnerPath(spec.RunnerPath))
	}
	if spec.LibDir != "" {
		backend = append(backend, libkrun.WithLibDir(spec.LibDir))
	}
	spawner := vmmSpawner(redactor)
	if spawner == nil {
		spawner = runner.DefaultSpawner{}
	}
	backend = append(backend, libkrun.WithSpawner(identitySpawner{next: spawner, dataDir: microVMDataDir(spec.StateDir)}))
	opts := []microvm.Option{
		microvm.WithName("jailoc-" + spec.Workspace),
		microvm.WithCPUs(spec.CPUs),
		microvm.WithMemory(spec.MemoryMiB),
		microvm.WithDataDir(microVMDataDir(spec.StateDir)),
		microvm.WithCleanDataDir(),
		microvm.WithBackend(libkrun.NewBackend(backend...)),
		microvm.WithNetProvider(brokerProvider{path: nicSocket(spec.StateDir)}),
	}
	if spec.ImageCache != "" {
		opts = append(opts, microvm.WithImageCache(image.NewCache(spec.ImageCache)))
	}
	// JAILOC_VM_LOG_LEVEL (1=error ... 5=trace) makes libkrun log to the
	// runner log (microvm/vm.log) for diagnosing VMs that fail to start.
	if lvl, err := strconv.ParseUint(os.Getenv("JAILOC_VM_LOG_LEVEL"), 10, 32); err == nil && lvl > 0 && lvl <= 5 {
		opts = append(opts, microvm.WithLogLevel(uint32(lvl)))
	}
	return opts
}

// renderBuilderInit fills the placeholders of the builder's guest init.
func renderBuilderInit(spec Spec) string {
	return strings.NewReplacer(
		"@GATEWAY@", Gateway, "@GUEST@", GuestIP,
		"@DOCKER_PORT@", strconv.Itoa(DockerPort), "@AGENT_GID@", strconv.Itoa(agentGID),
		"@CONTROL@", controlDir(spec.StateDir), "@MTU@", strconv.Itoa(guest.MTU),
		"@DISK_SIZE@", strconv.FormatInt(diskSize(spec), 10),
	).Replace(initScript)
}

// builderOptions are the microvm options of a builder VM. With a CA bundle the
// builder's own image is pulled with a fetcher that trusts it, so a cold image
// cache works behind a TLS-intercepting proxy.
func builderOptions(spec Spec, redactor *consoleRedactor) ([]microvm.Option, error) {
	script := renderBuilderInit(spec)
	mounts := make([]microvm.VirtioFSMount, 0, len(spec.Shares))
	var table strings.Builder
	for i, s := range spec.Shares {
		tag := fmt.Sprintf("jailoc%d", i)
		mounts = append(mounts, microvm.VirtioFSMount{Tag: tag, HostPath: s.HostPath, ReadOnly: s.ReadOnly, SimplifiedOwnership: simplifiedOwnership})
		mode := "rw"
		if s.ReadOnly {
			mode = "ro"
		}
		fmt.Fprintf(&table, "%s\t%s\t%s\n", tag, mode, s.guestPath())
	}
	// The control share carries the shutdown request from the supervisor to
	// the guest init; it is the only state-dir content the guest sees.
	mounts = append(mounts, microvm.VirtioFSMount{Tag: "jailocctl", HostPath: controlDir(spec.StateDir), SimplifiedOwnership: simplifiedOwnership})
	fmt.Fprintf(&table, "%s\t%s\t%s\n", "jailocctl", "rw", controlDir(spec.StateDir))
	pem, err := builderCABundle(spec)
	if err != nil {
		return nil, err
	}
	opts := append(commonOptions(spec, redactor),
		microvm.WithDisks(builderDisks(spec)...),
		microvm.WithVirtioFS(mounts...),
		microvm.WithInitOverride("/bin/sh", "/jailoc-init.sh"),
		microvm.WithRootFSHook(func(rootfs string, _ *image.OCIConfig) error {
			if err := os.WriteFile(filepath.Join(rootfs, "jailoc-shares"), []byte(table.String()), 0o644); err != nil { //nolint:gosec // G306: read by the guest init
				return fmt.Errorf("write share table: %w", err)
			}
			if err := os.WriteFile(filepath.Join(rootfs, "jailoc-init.sh"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: guest init must be executable
				return fmt.Errorf("write guest init: %w", err)
			}
			if pem != nil {
				if err := os.WriteFile(filepath.Join(rootfs, "jailoc-ca.pem"), pem, 0o644); err != nil { //nolint:gosec // G306: public certificates
					return fmt.Errorf("write CA bundle: %w", err)
				}
			}
			return nil
		}),
	)
	if pem != nil {
		label := spec.CABundle
		if label == "" {
			label = UpstreamCAFile(spec.StateDir)
		}
		fetcher, err := caImageFetcherFromPEM(pem, label)
		if err != nil {
			return nil, fmt.Errorf("builder image fetcher: %w", err)
		}
		opts = append(opts, microvm.WithImageFetcher(fetcher))
	}
	return opts, nil
}

// diskSize is the size of the spec's data disk.
func diskSize(spec Spec) int64 {
	if spec.DiskSize == 0 {
		return DefaultDiskSize
	}
	return spec.DiskSize
}

// StateDiskPath is the sparse image of a workspace VM's persistent agent
// state disk in its state directory.
func StateDiskPath(stateDir string) string { return filepath.Join(stateDir, "state.img") }

// CacheDiskPath is the sparse image of a workspace VM's persistent cache disk
// in its state directory.
func CacheDiskPath(stateDir string) string { return filepath.Join(stateDir, "cache.img") }

func stateDiskSize(spec Spec) int64 {
	if spec.StateDiskSize <= 0 {
		return DefaultStateDiskSize
	}
	return spec.StateDiskSize
}

func cacheDiskSize(spec Spec) int64 {
	if spec.CacheDiskSize <= 0 {
		return DefaultCacheDiskSize
	}
	return spec.CacheDiskSize
}

// diskSetting names the configuration setting that sizes the spec's data
// disk: the shared builder's disk is [vm] builder_disk, every other Docker
// disk (an isolated builder's, a workspace's) is the workspace's docker_disk.
func diskSetting(spec Spec) string {
	if spec.Kind == KindBuilder && spec.Workspace == "builder" {
		return "[vm] builder_disk"
	}
	return "docker_disk"
}

// ensureDisk creates the sparse data disk, or grows it to size. libkrun
// releases built with imago < 0.2.5 truncate the image when a discard or
// write-zeroes request reaches its end (libkrun/libkrun#949), which mkfs does.
// A disk larger than size is refused: shrinking it would cut off the file
// system on it.
func ensureDisk(path string, size int64, setting string) error {
	st, err := os.Stat(path)
	if err == nil {
		if st.Size() > size {
			return fmt.Errorf("data disk %s is %d MiB, larger than the requested %d MiB, and cannot shrink: set %s to at least %dm", path, st.Size()>>20, size>>20, setting, (st.Size()+(1<<20-1))>>20)
		}
		if st.Size() < size {
			if err := os.Truncate(path, size); err != nil {
				return fmt.Errorf("grow data disk: %w", err)
			}
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat data disk: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return fmt.Errorf("create data disk: %w", err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return fmt.Errorf("size data disk: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close data disk: %w", err)
	}
	return nil
}

// waitDocker polls the Docker API behind the broker's unix socket forward.
func waitDocker(ctx context.Context, socket string, timeout time.Duration) error {
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		}},
	}
	deadline := time.Now().Add(timeout)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/_ping", nil)
		if err != nil {
			return fmt.Errorf("build docker ping: %w", err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("guest docker did not answer within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for guest docker: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

type brokerProvider struct{ path string }

func (p brokerProvider) Start(context.Context, propnet.Config) error {
	if _, err := os.Stat(p.path); err != nil {
		return fmt.Errorf("broker socket: %w", err)
	}
	return nil
}
func (p brokerProvider) SocketPath() string { return p.path }
func (brokerProvider) Stop()                {}

// stopGrace bounds how long the supervisor waits for the guest to shut down
// cleanly and for the broker to exit.
const stopGrace = 30 * time.Second

// guestShutdownWait is the part of stopGrace given to the guest init to stop
// dockerd, sync and unmount the data disk before the VM is stopped hard.
const guestShutdownWait = 20 * time.Second

// runnerExitWait bounds how long Stop waits for the runner process to be gone
// after go-microvm has stopped it (SIGKILL included).
const runnerExitWait = 10 * time.Second

// GuestDataDir is the per-VM directory shared read-write with the guest
// (the workspace VM mounts all of it, the builder only its control
// directory). The guest can change anything inside it, so the host only
// accesses it through OpenGuestData, which never follows a link out of it,
// and never stores host-only state such as keys or the spec in it.
func GuestDataDir(stateDir string) string { return filepath.Join(stateDir, "guest") }

// microVMDataDir is the go-microvm data directory of the VM in stateDir.
func microVMDataDir(stateDir string) string { return filepath.Join(stateDir, "microvm") }

// BootRootDir is the directory the VM in stateDir boots from: go-microvm
// fills it from the image and gives it to libkrun as the writable root, so
// the guest can change anything inside it.
func BootRootDir(stateDir string) string {
	return filepath.Join(microVMDataDir(stateDir), "rootfs-work")
}

// GuestReadOnlyDir is the per-VM directory the workspace VM mounts
// read-only: staged snapshots and copies of jailoc configuration. The
// VMM enforces read-only access, so the guest, root included, cannot change
// what it binds read-only.
func GuestReadOnlyDir(stateDir string) string { return filepath.Join(stateDir, "guest-ro") }

// DesktopFramesDir is the per-VM directory a desktop workspace VM shares
// with a DAX window at guest.DesktopFramesDir: the guest maps its files
// straight from host memory, so a host process mapping the same file sees
// frames written in the guest without a copy.
func DesktopFramesDir(stateDir string) string { return filepath.Join(stateDir, "frames") }

// OpenGuestData creates the guest data directory if needed and opens it as
// an os.Root.
func OpenGuestData(stateDir string) (*os.Root, error) {
	return openDataDir(GuestDataDir(stateDir), "guest data dir")
}

// OpenGuestReadOnly creates the read-only guest data directory if needed
// and opens it as an os.Root.
func OpenGuestReadOnly(stateDir string) (*os.Root, error) {
	return openDataDir(GuestReadOnlyDir(stateDir), "read-only guest data dir")
}

func openDataDir(dir, what string) (*os.Root, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", what, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", what, err)
	}
	return root, nil
}

// Paths inside the guest data directory.
const (
	// ControlName is the control directory: shutdown and reload requests
	// and the guest's exec log.
	ControlName = "control"
	// ExecLogName is the guest's process log of the running boot.
	ExecLogName = ControlName + "/" + guest.ExecLogFile
	// PrevExecLogName is the process log of the previous boot.
	PrevExecLogName = "exec.prev.jsonl"
)

func controlDir(stateDir string) string { return filepath.Join(GuestDataDir(stateDir), ControlName) }

// BuilderControlDir is the only part of its guest data directory that the
// builder VM in stateDir shares with the guest, read-write.
func BuilderControlDir(stateDir string) string { return controlDir(stateDir) }

// WriteControl writes name into the control directory atomically and nudges
// the guest SSH listener so jailoc-guest wakes from its control loop at once.
func WriteControl(stateDir, name string, data []byte) error {
	root, err := OpenGuestData(stateDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tmp := path.Join(ControlName, name+".tmp")
	if err := root.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := root.Rename(tmp, path.Join(ControlName, name)); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if c, err := net.DialTimeout("unix", SSHSocket(stateDir), 50*time.Millisecond); err == nil {
		_ = c.Close()
	}
	return nil
}

// ReadControl reads name from the control directory.
func ReadControl(stateDir, name string) ([]byte, error) {
	root, err := OpenGuestData(stateDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return readRegular(root, path.Join(ControlName, name), maxControlFile)
}

// maxControlFile bounds the control files jailoc reads back from the guest.
const maxControlFile = 1 << 20

// readRegular reads name inside root when it is a regular file of at most
// maxSize bytes. The guest can write below root, so the file is opened
// without blocking (a FIFO would block a plain open) and read with a bound.
func readRegular(root *os.Root, name string, maxSize int64) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	if info.Size() > maxSize {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, maxSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if int64(len(data)) > maxSize {
		return nil, fmt.Errorf("%s is larger than %d bytes", name, maxSize)
	}
	return data, nil
}

// resetControl starts a boot with an empty control directory and keeps the
// exec log of the previous boot.
func resetControl(stateDir string) error {
	root, err := OpenGuestData(stateDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Rename(ExecLogName, PrevExecLogName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("keep previous exec log: %w", err)
	}
	if err := root.RemoveAll(ControlName); err != nil {
		return fmt.Errorf("reset vm control dir: %w", err)
	}
	if err := root.Mkdir(ControlName, 0o700); err != nil {
		return fmt.Errorf("create vm control dir: %w", err)
	}
	return nil
}

// TrafficLog is the network broker's event log.
func TrafficLog(stateDir string) string { return filepath.Join(stateDir, "broker.jsonl") }

// PolicyFile is the network policy the broker reloads on SIGHUP.
func PolicyFile(stateDir string) string { return filepath.Join(stateDir, "policy.json") }

// BrokerRuntimeFile lists the published ports and the host services (SSH
// agent, host_ports) the broker reapplies on SIGHUP.
func BrokerRuntimeFile(stateDir string) string { return filepath.Join(stateDir, "runtime.json") }

// WriteBrokerRuntime writes the broker runtime file of spec.
func WriteBrokerRuntime(spec Spec) error {
	type forward struct {
		Host      string `json:"host"`
		GuestPort int    `json:"guest_port"`
	}
	type service struct {
		GuestPort uint16 `json:"guest_port"`
		Path      string `json:"path,omitempty"`
		TCP       string `json:"tcp,omitempty"`
	}
	rt := struct {
		Forwards []forward `json:"forwards"`
		Services []service `json:"services"`
	}{Forwards: []forward{}, Services: []service{}}
	for _, f := range spec.Forwards {
		rt.Forwards = append(rt.Forwards, forward{Host: fmt.Sprintf("127.0.0.1:%d", f.HostPort), GuestPort: f.GuestPort})
	}
	if spec.Kind == KindWorkspace && spec.SSHAgent != "" {
		rt.Services = append(rt.Services, service{GuestPort: guest.SSHAgentPort, Path: spec.SSHAgent})
	}
	if spec.Kind == KindWorkspace && spec.GPGAgent != "" {
		rt.Services = append(rt.Services, service{GuestPort: guest.GPGAgentPort, Path: spec.GPGAgent})
	}
	if spec.Kind == KindWorkspace {
		for _, h := range spec.HostServices {
			rt.Services = append(rt.Services, service{GuestPort: h.GuestPort, Path: h.Path, TCP: h.TCP})
		}
	}
	data, err := json.Marshal(rt)
	if err != nil {
		return fmt.Errorf("encode broker runtime: %w", err)
	}
	return writeFileAtomic(BrokerRuntimeFile(spec.StateDir), data)
}

// WritePolicy writes the network policy of spec.
func WritePolicy(spec Spec) error {
	return writeFileAtomic(PolicyFile(spec.StateDir), spec.Policy)
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("install %s: %w", filepath.Base(path), err)
	}
	return nil
}

type vmHandle struct {
	vm       *microvm.VM
	stateDir string
	nicDown  <-chan struct{}
}

func (h vmHandle) Alive() bool {
	info, err := h.vm.Status(context.Background())
	return err == nil && info.Active
}

// Stop asks the guest init to shut down cleanly through the control share
// (the builder's dockerd flushes its state to the data disk, the workspace
// guest ends its sessions and syncs), then stops the VM.
func (h vmHandle) Stop(ctx context.Context) error {
	if h.Alive() {
		if err := WriteControl(h.stateDir, "shutdown", nil); err == nil {
			wait, cancel := context.WithTimeout(ctx, guestShutdownWait)
			tick := time.NewTicker(10 * time.Millisecond)
			for h.Alive() && wait.Err() == nil {
				select {
				case <-wait.Done():
				case <-h.nicDown:
					h.nicDown = nil
				case <-tick.C:
				}
			}
			tick.Stop()
			cancel()
		}
	}
	// go-microvm stops waiting for the runner as soon as its executable can
	// no longer be read, which happens early in the exit of a process: its
	// memory is released first, while it still holds the shares and the
	// virtio-fs connections. Wait for the process itself, so that a supervisor
	// that is gone means a runner that is gone.
	rec, recErr := readRunnerRecord(microVMDataDir(h.stateDir))
	if err := h.vm.Stop(ctx); err != nil {
		return err
	}
	if recErr != nil {
		return fmt.Errorf("read runner identity: %w", recErr)
	}
	if rec == nil {
		return nil
	}
	if err := waitProcessGone(rec.PID, rec.Identity, runnerExitWait); err != nil {
		return fmt.Errorf("wait for the VM runner to exit: %w", err)
	}
	return nil
}
