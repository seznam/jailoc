//go:build darwin || linux

package cmd

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/fatih/color"
	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

const reloadTimeout = 15 * time.Second

// reloadVM applies the current configuration to a running workspace VM
// without restarting it: network policy (allowed_hosts, allowed_networks,
// the [network] DNS settings), published ports, host ports, the SSH agent,
// the CA bundle, snapshots, the time zone, environment and secrets. Settings
// that need a new VM are reported, not applied.
func reloadVM(ctx context.Context, cfg *config.Config, ws *workspace.Resolved, purgeCache bool) error {
	return withReloadLock(ctx, ws.Name, func() error {
		return reloadVMLocked(ctx, cfg, ws, purgeCache)
	})
}

// reloadVMLocked is the reload transaction; callers hold the workspace's
// reload lock so concurrent reloads cannot overwrite each other's reload
// request and acknowledgment files.
func reloadVMLocked(ctx context.Context, cfg *config.Config, ws *workspace.Resolved, purgeCache bool) error {
	stateDir := vmStateDir(ws.Name)
	st, err := runningVM(stateDir)
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("workspace %q is not running; start it with `jailoc up %s`", ws.Name, ws.Name)
	}
	runningSpec, err := vm.ReadSpec(stateDir)
	if err != nil {
		return err
	}
	running := *runningSpec
	if running.Guest == nil {
		return fmt.Errorf("workspace %q: running VM has no guest configuration; run `jailoc restart %s`", ws.Name, ws.Name)
	}
	if err := checkTmpReload(ws, running); err != nil {
		return err
	}
	want, snapshots, err := reloadSpec(ctx, ws, running)
	if err != nil {
		return err
	}
	payload, err := secretsPayload(ctx, ws, want, purgeCache)
	if err != nil {
		return err
	}
	binds := running.Guest.Snapshots
	if snapshotsReloadable(running) {
		if binds, err = stageSnapshots(ws, stateDir, snapshots, snapshotGeneration(running.Guest.Snapshots)); err != nil {
			return err
		}
	}

	next := running
	next.Policy = want.Policy
	next.Forwards = want.Forwards
	next.SSHAgent = want.SSHAgent
	next.GPGAgent = want.GPGAgent
	next.HostServices = want.HostServices
	next.UpstreamProxy = want.UpstreamProxy
	next.CABundle = want.CABundle
	g := reloadedGuest(*running.Guest, *want.Guest, binds, proxyReloadable(running))
	if !servicesReloadable(running) {
		// An older guest ignores Reload.Services; restartOnlyChanges
		// reports the change until a restart applies it.
		g.Services = running.Guest.Services
	}
	next.Guest = &g

	ev, err := reloadBroker(next, st.BrokerPID, brokerReloadTimeout(running, next))
	if err != nil {
		return fmt.Errorf("reload network broker of workspace %q: %w", ws.Name, err)
	}
	if w := upstreamReloadWarning(ev); w != "" {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: workspace %s: %s\n", ws.Name, w)
	}
	// The guest reloads its CA bundle below; compose it from the CA the
	// broker now publishes, which a failed upstream reload left unchanged.
	if next.UpstreamProxy {
		if err := vm.ComposeGuestCABundle(stateDir, next.CABundle); err != nil {
			return fmt.Errorf("reload workspace %q: compose guest CA bundle: %w", ws.Name, err)
		}
	}
	if err := reloadGuest(stateDir, g, tmpReloadTTL(running, want.Guest.Tmp), reloadProxyPorts(running, g)); err != nil {
		return fmt.Errorf("reload workspace %q: %w", ws.Name, err)
	}
	// The guest has applied tmp_ttl; record only it, the rest of /tmp needs a restart.
	g.Tmp = reloadedTmp(running, want.Guest.Tmp)
	if err := vm.WriteSpec(next); err != nil {
		return err
	}
	if err := deliverSecrets(ctx, stateDir, payload); err != nil {
		return fmt.Errorf("deliver secrets to workspace %q: %w", ws.Name, err)
	}
	// After the secrets, so that services the reload starts get them. Sent on
	// every reload, not only when the spec differs: the spec is written before
	// this step, so a reload that failed in between would otherwise leave the
	// guest's services behind. The guest keeps unchanged services running.
	if servicesReloadable(running) {
		if err := reloadGuestContext(ctx, stateDir, g, nil, nil, reloadServices(g)); err != nil {
			return fmt.Errorf("reload services of workspace %q: %w", ws.Name, err)
		}
	}
	_, _ = color.New(color.FgGreen).Printf("Workspace %s reloaded\n", ws.Name)
	warnBuildInputExposure(os.Stderr, cfg, ws.Name, running, vmRootDir())
	changed := restartOnlyChanges(running, want)
	if len(changed) > 0 {
		_, _ = color.New(color.FgYellow).Printf("Changes to %s apply after `jailoc restart %s` (this ends running sessions)\n", joinList(changed), ws.Name)
	}
	live := *ws
	live.Proxy = liveProxyRoutes(ws.Proxy, g.Desktop != nil)
	if len(live.Proxy) == 0 {
		pruneBackgroundProxy()
	} else if !slices.Contains(changed, "proxy") {
		autoManageProxyOnUp(ctx, &live, os.Stdout, os.Stderr)
	}
	return nil
}

// runningProxyPorts are the guest ports the running VM reserves for the proxy
// relay and the desktop: the relay port itself, the ports of its desktop
// (desktopPorts) and, when only a restart changes the relay allowlist, that
// allowlist. They stay reserved whatever the configuration now says, until a
// restart. A reload replaces the allowlist of a VM that supports it, so the
// configuration alone decides its route ports.
func runningProxyPorts(running vm.Spec) map[int]string {
	reserved := map[int]string{}
	g := running.Guest
	if g == nil {
		return reserved
	}
	maps.Copy(reserved, desktopPorts(g.Desktop))
	if g.ProxyRelay == nil {
		return reserved
	}
	reserved[guest.ProxyRelayPort] = "the proxy relay"
	if proxyReloadable(running) {
		return reserved
	}
	for _, p := range g.ProxyRelay.Ports {
		reserved[int(p)] = "a proxy route of the running VM"
	}
	return reserved
}

// checkReloadProxyCollision fails a reload that would publish or mirror, as a
// host port or a published port, a guest port that the running VM still
// serves through its proxy relay. The configuration may have dropped proxy
// since the VM started, so config validation does not catch it, and a guest
// whose relay allowlist a reload cannot change keeps serving those ports
// until a restart.
func checkReloadProxyCollision(name string, running, want vm.Spec) error {
	reserved := runningProxyPorts(running)
	if len(reserved) == 0 {
		return nil
	}
	var asked []int
	for _, s := range want.HostServices {
		asked = append(asked, int(s.GuestPort))
	}
	if want.Guest != nil {
		for _, p := range want.Guest.HostPorts {
			asked = append(asked, int(p))
		}
	}
	for _, f := range want.Forwards {
		asked = append(asked, f.GuestPort)
	}
	slices.Sort(asked)
	for _, port := range slices.Compact(asked) {
		if what, ok := reserved[port]; ok {
			return fmt.Errorf("workspace %q: host_ports or ports use guest port %d, which the running VM serves as %s; run `jailoc restart %s` to apply it (this ends running sessions)", name, port, what, name)
		}
	}
	return checkReloadDesktopRoutes(name, running, want)
}

// desktopPorts are the guest ports the desktop d serves, by what serves
// them: the Selkies web port and, with Chrome, its CDP port. None without a
// desktop.
func desktopPorts(d *guest.Desktop) map[int]string {
	ports := map[int]string{}
	if d == nil {
		return ports
	}
	ports[guest.DesktopPort] = "the desktop"
	if d.Chrome {
		ports[guest.ChromeCDPPort] = "the desktop Chrome"
	}
	return ports
}

// droppedDesktopRoute returns the first route port of routes that the
// desktop running still serves but the desktop want no longer has, and what
// serves it: only a restart stops it, so the route would serve the running
// desktop. ok is false when there is none. A desktop the configuration keeps
// reserves its ports itself.
func droppedDesktopRoute(running, want *guest.Desktop, routes []int) (port int, what string, ok bool) {
	kept := desktopPorts(want)
	served := desktopPorts(running)
	for _, p := range routes {
		if what, ok := served[p]; ok {
			if _, ok := kept[p]; !ok {
				return p, what, true
			}
		}
	}
	return 0, "", false
}

// checkReloadDesktopRoutes fails a reload whose proxy routes use a guest port
// of the desktop the running VM still runs because the configuration dropped
// desktop.enable or desktop.chrome since the VM started.
func checkReloadDesktopRoutes(name string, running, want vm.Spec) error {
	if running.Guest == nil || want.Guest == nil || want.Guest.ProxyRelay == nil {
		return nil
	}
	var routes []int
	for _, p := range want.Guest.ProxyRelay.Ports {
		routes = append(routes, int(p))
	}
	if p, what, ok := droppedDesktopRoute(running.Guest.Desktop, want.Guest.Desktop, routes); ok {
		return fmt.Errorf("workspace %q: a proxy route uses guest port %d, which the running VM serves as %s; run `jailoc restart %s` to apply it (this ends running sessions)", name, p, what, name)
	}
	return nil
}

// reloadedGuest is the guest configuration of a reloaded VM: running with the
// reloadable settings of want. The proxy relay allowlist is that of want when
// liveProxy says the running guest replaces it on a reload (the guest runs a
// relay then, empty without routes); otherwise it stays that of the running
// VM, and only a restart changes it.
func reloadedGuest(running, want guest.Config, binds []guest.Snapshot, liveProxy bool) guest.Config {
	g := running
	if liveProxy {
		g.ProxyRelay = &guest.ProxyRelay{}
		if want.ProxyRelay != nil {
			g.ProxyRelay.Ports = slices.Clone(want.ProxyRelay.Ports)
		}
	}
	g.CABundle = want.CABundle
	g.SSHAgent = want.SSHAgent
	g.GPGAgent = want.GPGAgent
	g.HostPorts = want.HostPorts
	g.Snapshots = binds
	g.TimeZone = want.TimeZone
	g.Services = slices.Clone(want.Services)
	return g
}

// reloadSpec computes the workspace spec for the current configuration
// without building an image, and the snapshots to stage. It fails a
// configuration that collides with the proxy ports the running VM serves.
func reloadSpec(ctx context.Context, ws *workspace.Resolved, running vm.Spec) (vm.Spec, []snapshot, error) {
	if err := validateSecretSources(ws); err != nil {
		return vm.Spec{}, nil, fmt.Errorf("validate secrets for workspace %q: %w", ws.Name, err)
	}
	buildCA, err := prepareCABundle(ws)
	if err != nil {
		return vm.Spec{}, nil, fmt.Errorf("prepare CA bundle for workspace %q: %w", ws.Name, err)
	}
	cacheDir := workspaceCacheDir(ws.Name)
	if err := writeAgentFiles(ws, cacheDir); err != nil {
		return vm.Spec{}, nil, err
	}
	shares, err := vmReloadShares(ws, running)
	if err != nil {
		return vm.Spec{}, nil, err
	}
	// Refreshes the configuration and cache copies the guest reads.
	internal, err := vmGuestData(ws, cacheDir, shares, false)
	if err != nil {
		return vm.Spec{}, nil, err
	}
	allShares := slices.Concat(shares, running.Shares)
	snapshots, err := vmSnapshots(ws, allShares)
	if err != nil {
		return vm.Spec{}, nil, err
	}
	if err := checkSnapshots(ws, snapshots, allShares); err != nil {
		return vm.Spec{}, nil, err
	}
	// Paths and mounts change only on restart, so check the running shares.
	warnDanglingShareLinks(ws, running.Shares, snapshots)
	rt := vmRuntimeFiles{runner: running.RunnerPath, libDir: running.LibDir, guest: running.GuestBinary}
	spec, err := workspaceSpec(ctx, ws, rt, running.Image, shares, nil, buildCA)
	if err != nil {
		return vm.Spec{}, nil, err
	}
	spec.Guest.Binds = internal
	// Check the desired spec before the live desktop route joins its relay
	// allowlist: that route is the running desktop, not a wanted route.
	if err := checkReloadProxyCollision(ws.Name, running, spec); err != nil {
		return vm.Spec{}, nil, err
	}
	// Only a restart toggles the desktop, so the relay allowlist keeps the
	// desktop route of the desktop the running VM runs, whatever the
	// configuration now says.
	spec.Guest.ProxyRelay = &guest.ProxyRelay{Ports: proxyRelayPorts(liveProxyRoutes(ws.Proxy, running.Guest.Desktop != nil))}
	spec.Docker = ws.EnableDocker
	if spec.Docker {
		spec.Guest.Docker = &guest.Docker{Disk: guest.DockerDisk}
	}
	spec.Guest.NoPrivilegeEscalation = ws.ProtectGit
	if spec.Policy, err = reloadPolicy(ctx, ws, running); err != nil {
		return vm.Spec{}, nil, err
	}
	return spec, snapshots, nil
}

const (
	// policyVersionRules is the broker policy version that introduced
	// internal_zones, the newest feature a policy without the features
	// below relies on.
	policyVersionRules = 1
	// policyVersionHTTP is the broker policy version that introduced http
	// rules and TLS inspection.
	policyVersionHTTP = 2
	// policyVersionQuiet is the broker policy version that introduced rules
	// with quiet set.
	policyVersionQuiet = 3
	// policyVersionUpstream is the broker policy version that introduced
	// the upstream proxy.
	policyVersionUpstream = 4
)

// requiredBrokerPolicy is the oldest broker policy version that can enforce
// the workspace's rules.
func requiredBrokerPolicy(ws *workspace.Resolved) int {
	switch {
	case ws.UpstreamProxy != nil:
		return policyVersionUpstream
	case ws.HasQuietRules():
		return policyVersionQuiet
	case ws.InspectsHTTP():
		return policyVersionHTTP
	}
	return policyVersionRules
}

// reloadPolicy builds the broker policy for the running VM. IPv6 stays off
// when the guest booted without it, which only a restart changes, and when
// the running broker predates the ipv6 policy field and would reject it.
// A running VM whose broker predates the current policy version (rules before
// guest protocol 3, internal_zones before netbroker.PolicyVersion 1) cannot
// be reloaded in place: the broker would reject the policy or enforce it
// with older semantics, such as letting any allowed name resolve to private
// addresses. Only http rules (policy version 2) and rules with log = false
// (policy version 3) need a newer broker, so upgrading jailoc does not force
// a restart of workspaces without them. The upstream proxy (policy version
// 4) needs a current broker with or without rules: an older one would ignore
// it and send egress directly.
func reloadPolicy(ctx context.Context, ws *workspace.Resolved, running vm.Spec) ([]byte, error) {
	rules := len(ws.NetworkRules) > 0 || ws.DNSUpstream != "" || len(ws.InternalZones) > 0 || ws.UpstreamProxy != nil
	need := requiredBrokerPolicy(ws)
	if rules && (running.GuestProtocol < 3 || running.BrokerPolicy < need) {
		return nil, fmt.Errorf("workspace %q runs a network broker from an older jailoc version; run `jailoc restart %s` to apply the new network rules", ws.Name, ws.Name)
	}
	if ws.IPv6 && (running.GuestProtocol < 2 || running.Guest == nil || !running.Guest.IPv6) {
		v4 := *ws
		v4.IPv6 = false
		ws = &v4
	}
	return vmPolicy(ctx, ws)
}

// liveProxyGuestProtocol is the first guest protocol that always runs the proxy
// relay and replaces its allowlist from Reload.ProxyPorts.
const liveProxyGuestProtocol = 5

// proxyReloadable reports whether a reload changes the proxy routes of the
// running VM: its guest always runs the relay, behind a broker forward that
// exists from boot, and replaces the relay allowlist live. Older VMs apply
// proxy changes at the next restart.
func proxyReloadable(running vm.Spec) bool {
	return running.GuestProtocol >= liveProxyGuestProtocol
}

// reloadProxyPorts is the relay allowlist a reload sends to the running guest,
// nil when the guest cannot replace it. The list is never nil when set, so it
// encodes as [] rather than null.
func reloadProxyPorts(running vm.Spec, g guest.Config) *[]uint16 {
	if !proxyReloadable(running) {
		return nil
	}
	ports := []uint16{}
	ports = append(ports, guestProxyPorts(&g)...)
	return &ports
}

// snapshotsReloadable reports whether the running VM can rebind snapshots:
// its guest speaks the current protocol, which has the snapshots in its
// internal share. Otherwise restartOnlyChanges reports the guest difference.
func snapshotsReloadable(running vm.Spec) bool {
	return guestCompatible(running)
}

// desktopRestartChanges names the desktop settings that differ between the
// running guest desktop and the wanted one (nil means no desktop) and
// between the Chrome versions they run (vm.Spec.ChromeVersion). A running
// spec without a version records none to compare.
func desktopRestartChanges(running, want *guest.Desktop, runningVersion, wantVersion string) []string {
	switch {
	case (running != nil) != (want != nil):
		return []string{"desktop.enable"}
	case running != nil && running.Chrome != want.Chrome:
		return []string{"desktop.chrome"}
	case running != nil && running.Chrome && runningVersion != "" && runningVersion != wantVersion:
		return []string{"desktop.chrome_version"}
	}
	return nil
}

// restartOnlyChanges names the settings that differ between the running VM
// and the configuration but cannot change while the VM runs.
func restartOnlyChanges(running, want vm.Spec) []string {
	var out []string
	// A new profile also changes shares and binds; report it once.
	profileChanged := running.Profile != want.Profile || running.EphemeralProfile != want.EphemeralProfile
	if profileChanged {
		out = append(out, "profile")
	}
	if !profileChanged && (!slices.Equal(sortedShares(running.Shares), sortedShares(want.Shares)) || !slices.Equal(running.Guest.Binds, want.Guest.Binds)) {
		out = append(out, "paths and mounts")
	}
	// The image was built with the bundle of its first start. A VM that
	// predates the record, or runs an image jailoc did not build, has none.
	if running.BuildCA != "" && want.BuildCA != "" && running.BuildCA != want.BuildCA {
		out = append(out, "ca_bundle (for image builds)")
	}
	if running.CPUs != want.CPUs {
		out = append(out, "cpu")
	}
	if running.MemoryMiB != want.MemoryMiB {
		out = append(out, "memory")
	}
	if running.Docker && want.Docker && cmp.Or(running.DiskSize, int64(vm.DefaultDiskSize)) != cmp.Or(want.DiskSize, int64(vm.DefaultDiskSize)) {
		out = append(out, "docker_disk")
	}
	if running.StateDisk && want.StateDisk && cmp.Or(running.StateDiskSize, int64(vm.DefaultStateDiskSize)) != cmp.Or(want.StateDiskSize, int64(vm.DefaultStateDiskSize)) {
		out = append(out, "state_disk")
	}
	if running.CacheDisk && want.CacheDisk && cmp.Or(running.CacheDiskSize, int64(vm.DefaultCacheDiskSize)) != cmp.Or(want.CacheDiskSize, int64(vm.DefaultCacheDiskSize)) {
		out = append(out, "cache_disk")
	}
	if running.Docker != want.Docker {
		out = append(out, "enable_docker")
	}
	out = append(out, tmpRestartChanges(running.Guest.Tmp, want.Guest.Tmp)...)
	if running.Guest.NoPrivilegeEscalation != want.Guest.NoPrivilegeEscalation {
		out = append(out, "protect_git")
	}
	if guestIPv6(running) != want.Guest.IPv6 {
		out = append(out, "network.ipv6")
	}
	out = append(out, desktopRestartChanges(running.Guest.Desktop, want.Guest.Desktop, running.ChromeVersion, want.ChromeVersion)...)
	if !proxyReloadable(running) && !slices.Equal(guestProxyPorts(running.Guest), guestProxyPorts(want.Guest)) {
		out = append(out, "proxy")
	}
	if !servicesReloadable(running) && !slices.EqualFunc(running.Guest.Services, want.Guest.Services, sameGuestService) {
		out = append(out, "services")
	}
	// Specs written before jailoc ran other agents than OpenCode name none.
	agentChanged := cmp.Or(running.Agent, agent.Default) != want.Agent
	if agentChanged {
		out = append(out, "agent")
	}
	// The session environment differs on the same agent when the OpenCode 2
	// TUI plugin list (OPENCODE_CLI_CONFIG_CONTENT) changed.
	if !agentChanged && !slices.Equal(running.Guest.Env, want.Guest.Env) {
		out = append(out, "TUI plugins")
	}
	if !agentChanged && running.Guest.WorkDir != want.Guest.WorkDir {
		out = append(out, "the working directory")
	}
	if !agentChanged && !slices.Equal(running.Guest.Tmpfs, want.Guest.Tmpfs) {
		out = append(out, "tmpfs mounts")
	}
	if !guestCompatible(running) {
		out = append(out, "the jailoc guest (jailoc was upgraded)")
	}
	return out
}

func sortedShares(shares []vm.Share) []vm.Share {
	out := slices.Clone(shares)
	slices.SortFunc(out, func(a, b vm.Share) int {
		switch {
		case a.GuestPath < b.GuestPath:
			return -1
		case a.GuestPath > b.GuestPath:
			return 1
		}
		return 0
	})
	return out
}

func joinList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	out := ""
	for i, s := range items {
		switch {
		case i == 0:
			out = s
		case i == len(items)-1:
			out += " and " + s
		default:
			out += ", " + s
		}
	}
	return out
}

// reloadBroker writes the policy and runtime files of spec, signals the
// broker and waits up to timeout until it reports the reload in its log. It
// returns the reload event; an upstream proxy the broker could not apply is
// reported in it, not as an error, since the rest of the reload applies.
func reloadBroker(spec vm.Spec, pid int, timeout time.Duration) (brokerReload, error) {
	if pid <= 0 {
		return brokerReload{}, fmt.Errorf("broker pid unknown")
	}
	logPath := filepath.Join(spec.StateDir, "broker.jsonl")
	// Keep the current log open: if the broker rotates it before writing the
	// reload event, the earlier part stays readable through this descriptor.
	before, err := os.Open(logPath) //nolint:gosec // G304: jailoc-owned state path
	var offset int64
	if err == nil {
		defer func() { _ = before.Close() }()
		if info, err := before.Stat(); err == nil {
			offset = info.Size()
		}
	}
	if err := vm.WritePolicy(spec); err != nil {
		return brokerReload{}, err
	}
	if err := vm.WriteBrokerRuntime(spec); err != nil {
		return brokerReload{}, err
	}
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		return brokerReload{}, fmt.Errorf("signal broker: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ev, ok := brokerReloadEvent(before, offset, logPath); ok {
			if ev.PolicyError != "" {
				return ev, fmt.Errorf("invalid policy, the broker now denies all new connections: %s", ev.PolicyError)
			}
			if len(ev.RuntimeErrors) > 0 {
				return ev, fmt.Errorf("published ports and host ports: %s", joinList(ev.RuntimeErrors))
			}
			return ev, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return brokerReload{}, fmt.Errorf("broker did not confirm the reload within %s", timeout)
}

type brokerReload struct {
	Event         string   `json:"event"`
	PolicyError   string   `json:"policy_error"`
	RuntimeErrors []string `json:"runtime_errors"`
	// UpstreamError is set when the broker could not apply the upstream
	// proxy; UpstreamGeneration is the generation of the route it keeps.
	UpstreamError      string  `json:"upstream_error"`
	UpstreamGeneration *uint64 `json:"upstream_generation"`
}

// brokerReloadEvent returns the first reload event written to the log after
// offset. before is the log as opened before the reload, or nil when there
// was none; when the broker has since rotated the log, the file now at path
// is read from its start too.
func brokerReloadEvent(before *os.File, offset int64, path string) (brokerReload, bool) {
	if before != nil {
		if ev, ok := scanReloadEvent(io.NewSectionReader(before, offset, math.MaxInt64-offset)); ok {
			return ev, true
		}
	}
	cur, err := os.Open(path) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return brokerReload{}, false
	}
	defer func() { _ = cur.Close() }()
	if before != nil {
		prev, err1 := before.Stat()
		now, err2 := cur.Stat()
		if err1 != nil || err2 != nil || os.SameFile(prev, now) {
			return brokerReload{}, false
		}
	}
	return scanReloadEvent(cur)
}

func scanReloadEvent(r io.Reader) (brokerReload, bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var ev brokerReload
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Event == "reload" {
			return ev, true
		}
	}
	_ = sc.Err() // incomplete lines are ignored until the next poll
	return brokerReload{}, false
}

// reloadGuest asks the guest init to apply the CA bundle, SSH and GPG agents,
// host ports, snapshots and time zone of g and waits for its answer.
// tmpTTL, when set, replaces the /tmp expiry; proxyPorts, when set, replaces
// the proxy relay allowlist.
func reloadGuest(stateDir string, g guest.Config, tmpTTL *time.Duration, proxyPorts *[]uint16) error {
	return reloadGuestContext(context.Background(), stateDir, g, tmpTTL, proxyPorts, nil)
}

// reloadGuestContext is reloadGuest that stops waiting when ctx ends.
// services, when set, replaces the services of the guest.
func reloadGuestContext(ctx context.Context, stateDir string, g guest.Config, tmpTTL *time.Duration, proxyPorts *[]uint16, services *[]guest.Service) error {
	req := guest.Reload{Seq: time.Now().UnixNano(), CABundle: g.CABundle, SSHAgent: g.SSHAgent, GPGAgent: g.GPGAgent, HostPorts: g.HostPorts, Snapshots: g.Snapshots, TimeZone: g.TimeZone, TmpTTL: tmpTTL, ProxyPorts: proxyPorts, Services: services}
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode reload request: %w", err)
	}
	if err := vm.WriteControl(stateDir, guest.ReloadFile, data); err != nil {
		return fmt.Errorf("write reload request: %w", err)
	}
	deadline := time.Now().Add(reloadTimeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wait for the guest reload: %w", err)
		}
		var done guest.ReloadDone
		if b, err := vm.ReadControl(stateDir, guest.ReloadDoneFile); err == nil && json.Unmarshal(b, &done) == nil && done.Seq == req.Seq {
			if done.Error != "" {
				return fmt.Errorf("guest: %s", escapeLines(done.Error))
			}
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("the guest did not confirm the reload within %s; it may run a jailoc-guest from another jailoc version (`jailoc restart` updates it)", reloadTimeout)
}

// servicesGuestProtocol is the first guest protocol whose guest runs services
// and replaces them on a reload.
const servicesGuestProtocol = 9

// servicesReloadable reports whether the guest of the running VM applies
// Reload.Services. Older guests run no services; they start with the next
// restart.
func servicesReloadable(running vm.Spec) bool {
	return running.GuestProtocol >= servicesGuestProtocol
}

// reloadServices is the Reload.Services that replaces the guest's services
// with those of g. The list is never nil, so it encodes as [] rather than
// null, which the guest would read as "unchanged".
func reloadServices(g guest.Config) *[]guest.Service {
	services := slices.Clone(g.Services)
	if services == nil {
		services = []guest.Service{}
	}
	return &services
}

// sameGuestService reports whether two services run the same command under
// the same name.
func sameGuestService(a, b guest.Service) bool {
	return a.Name == b.Name && slices.Equal(a.Argv, b.Argv)
}
