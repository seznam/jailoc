//go:build linux

package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/stacklok/go-microvm/runner"
	"golang.org/x/sys/unix"
)

// libkrun's Linux virtio-fs server resolves names from the guest relative to
// the exported directory without confining them to it (a lookup of ".." or
// of a name with "/" reaches the rest of the host), so a guest that controls
// its kernel could make the VM process open any file the user can. The
// runner therefore starts under a Landlock domain that only grants the
// runtime, the VM's root file system and disks, the declared shares
// (read-only shares read-only), exactly its vm.log and console pipe files
// (nothing in their directory) and the directory of the network broker's
// socket. The domain needs Landlock ABI 3 (Linux 6.2) so that it handles
// truncation: only then do the write grants stop at what they name.

const (
	llRead     uint64 = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	llReadExec        = llRead | unix.LANDLOCK_ACCESS_FS_EXECUTE
	llWrite           = unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE
	llAll             = ^uint64(0)
	llFile            = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE |
		unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	// llBase are the rights of Landlock ABI 1 (EXECUTE through MAKE_SYM).
	llBase = 1<<13 - 1
)

// landlockRule grants access beneath path. Optional rules are skipped when
// the path does not exist.
type landlockRule struct {
	path     string
	access   uint64
	optional bool
}

// vmmSpawner starts the VM runner confined by Landlock.
func vmmSpawner(redactor *consoleRedactor) runner.Spawner {
	return confinedSpawner{redactor: redactor}
}

type confinedSpawner struct {
	redactor *consoleRedactor
}

// runnerProbe, when set, is called before confinement and returns the probe
// to run on the confined thread right after the runner started, so whatever
// it starts shares the runner's Landlock domain, plus a finish func that
// releases what the probe opened outside the domain. Both may be nil. Only VM
// integration builds set it (vmm_sandbox_probe_linux.go).
var runnerProbe func(cfg runner.Config) (run func(runnerPID int), finish func())

func (s confinedSpawner) Spawn(ctx context.Context, cfg runner.Config) (runner.ProcessHandle, error) {
	if len(cfg.VsockPorts) > 0 {
		return nil, fmt.Errorf("start confined VM runner: vsock ports are not permitted (%d configured)", len(cfg.VsockPorts))
	}
	var err error
	if cfg.RunnerPath, err = resolveRunnerPath(cfg.RunnerPath); err != nil {
		return nil, fmt.Errorf("start confined VM runner: %w", err)
	}
	if err := prepareVMLog(cfg.VMLogPath); err != nil {
		return nil, fmt.Errorf("start confined VM runner: %w", err)
	}
	pipePath, waitConsole, err := startConsolePipe(cfg.ConsoleLog, s.redactor)
	if err != nil {
		return nil, fmt.Errorf("start confined VM runner: %w", err)
	}
	if pipePath != "" {
		cfg.ConsoleLog = pipePath
	}
	var probe func(runnerPID int)
	if runnerProbe != nil {
		var finish func()
		probe, finish = runnerProbe(cfg)
		if finish != nil {
			defer finish()
		}
	}
	var proc *runner.Process
	err = startConfined(vmmRules(cfg), func() error {
		var err error
		proc, err = runner.SpawnProcess(ctx, cfg)
		if err == nil && probe != nil {
			probe(proc.PID())
		}
		return err
	})
	if err != nil {
		waitConsole()
		return nil, fmt.Errorf("start confined VM runner: %w", err)
	}
	// The pipe writer stays open until Stop, after the runner has exited, so
	// the reader cannot see EOF before libkrun opens the pipe.
	return consoleProcessHandle{ProcessHandle: proc, wait: waitConsole}, nil
}

// resolveRunnerPath resolves symlinks in the runner path. go-microvm compares
// the path with /proc/PID/exe, which never contains a symlink, so an
// unresolved path makes a live runner look dead. It also makes the Landlock
// rule name the file the runner executes.
func resolveRunnerPath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve runner path %s: %w", path, err)
	}
	return resolved, nil
}

// prepareVMLog creates the runner's log file before confinement. The runner
// opens it with O_CREATE|O_TRUNC, so without this the Landlock domain would
// have to let it create files in the log directory. O_NOFOLLOW makes a
// symlink at the path an error instead of a redirect.
func prepareVMLog(path string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return fmt.Errorf("prepare VM log %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat VM log %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("VM log %s is not a regular file", path)
	}
	return nil
}

// vmmRules lists what the runner of cfg may access.
func vmmRules(cfg runner.Config) []landlockRule {
	var rules []landlockRule
	// Dynamic loader, system libraries, CPU and memory information.
	for _, p := range []string{"/usr", "/lib", "/lib64", "/lib32", "/libx32", "/bin", "/sbin", "/nix/store"} {
		rules = append(rules, landlockRule{path: p, access: llReadExec, optional: true})
	}
	for _, p := range []string{"/etc/ld.so.cache", "/etc/ld.so.preload", "/etc/localtime"} {
		rules = append(rules, landlockRule{path: p, access: llRead, optional: true})
	}
	// libkrun uses /proc/self/fd and reads CPU topology from sysfs. Landlock's
	// process scoping still limits sensitive proc files to processes in the same
	// domain, so unrelated process environments, memory, and descriptors remain unavailable.
	for _, p := range []string{"/proc", "/sys"} {
		rules = append(rules, landlockRule{path: p, access: llRead, optional: true})
	}
	// Grant only the devices the runner opens.
	rules = append(rules, landlockRule{path: "/dev/kvm", access: llRead | llWrite | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV, optional: true})
	for _, p := range []string{"/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom"} {
		rules = append(rules, landlockRule{path: p, access: llRead | llWrite, optional: true})
	}

	if cfg.RunnerPath != "" {
		rules = append(rules, landlockRule{path: cfg.RunnerPath, access: llReadExec})
	}
	for _, d := range filepath.SplitList(cfg.LibDir) {
		if d != "" {
			rules = append(rules, landlockRule{path: d, access: llReadExec})
		}
	}
	if cfg.RootPath != "" {
		rules = append(rules, landlockRule{path: cfg.RootPath, access: llAll})
	}
	for _, m := range cfg.VirtioFS {
		access := llAll
		if m.ReadOnly {
			access = llRead
		}
		rules = append(rules, landlockRule{path: m.HostPath, access: access})
	}
	for _, d := range cfg.Disks {
		access := llRead | llWrite
		if d.ReadOnly {
			access = llRead
		}
		rules = append(rules, landlockRule{path: d.HostPath, access: access})
	}
	// The runner's log (opened O_CREATE|O_TRUNC; prepareVMLog created it) and
	// the console pipe (startConsolePipe created it). Exact files only: a
	// grant on their directory would let the runner create, and with the
	// read right read, siblings such as the host-written console log.
	for _, p := range []string{cfg.VMLogPath, cfg.ConsoleLog} {
		if p != "" {
			rules = append(rules, landlockRule{path: p, access: llWrite})
		}
	}
	// The broker's NIC socket. jailoc configures no vsock ports.
	if cfg.NetSocket != "" {
		rules = append(rules, landlockRule{path: filepath.Dir(cfg.NetSocket), access: unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX})
	}
	return rules
}

// startConfined runs start on a fresh OS thread restricted by rules, so the
// processes start creates inherit the restriction. The thread never returns
// to the Go scheduler: it stays locked and exits with its goroutine.
func startConfined(rules []landlockRule, start func() error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := restrictThread(rules); err != nil {
			done <- err
			return
		}
		done <- start()
	}()
	return <-done
}

// restrictThread applies a Landlock domain allowing only rules to the
// calling thread.
func restrictThread(rules []landlockRule) error {
	ruleset, handled, err := createRuleset()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(ruleset) }()
	for _, r := range rules {
		if err := addRule(ruleset, handled, r); err != nil {
			return err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); errno != 0 {
		return fmt.Errorf("apply Landlock ruleset: %w", errno)
	}
	return nil
}

// handledForABI returns the file system rights a ruleset of the kernel's
// Landlock ABI handles. It requires ABI 3: ABI 2 cannot handle TRUNCATE, so
// the runner could truncate files outside its Landlock write grants.
func handledForABI(abi uintptr) (uint64, error) {
	if abi < 3 {
		return 0, fmt.Errorf("confining the VM process needs Landlock ABI 3 (Linux 6.2 or later), the kernel has ABI %d", abi)
	}
	handled := uint64(llBase | unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_TRUNCATE)
	if abi >= 5 {
		handled |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	return handled, nil
}

// createRuleset creates a ruleset handling every file system right the
// kernel supports.
func createRuleset() (fd int, handled uint64, err error) {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return -1, 0, fmt.Errorf("confining the VM process needs Landlock (Linux 6.2 or later with Landlock enabled): %w", errno)
	}
	handled, err = handledForABI(abi)
	if err != nil {
		return -1, 0, err
	}
	// Restricting Unix socket connections is newer; use it when available.
	for _, h := range []uint64{handled | unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX, handled} {
		attr := unix.LandlockRulesetAttr{Handled_access_fs: h}
		r, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0) //nolint:gosec // G103: Landlock has no x/sys wrapper
		if errno == 0 {
			return int(r), h, nil
		}
		if !errors.Is(errno, unix.EINVAL) {
			return -1, 0, fmt.Errorf("create Landlock ruleset: %w", errno)
		}
	}
	return -1, 0, errors.New("create Landlock ruleset: kernel rejected the handled rights")
}

func addRule(ruleset int, handled uint64, r landlockRule) error {
	fd, err := unix.Open(r.path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if r.optional && errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("open %s for the Landlock ruleset: %w", r.path, err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s for the Landlock ruleset: %w", r.path, err)
	}
	access := r.access & handled
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		access &= llFile
	}
	if access == 0 {
		return nil
	}
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)} //nolint:gosec // G115: file descriptors fit in int32
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH,
		uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 { //nolint:gosec // G103: Landlock has no x/sys wrapper
		return fmt.Errorf("add Landlock rule for %s: %w", r.path, errno)
	}
	return nil
}
