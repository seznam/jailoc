//go:build linux

package vm

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/go-microvm/runner"
	"golang.org/x/sys/unix"
)

// runnerHelperEnv makes the test binary act as a long-lived VM runner, so
// tests can spawn a real process through confinedSpawner.
const runnerHelperEnv = "JAILOC_TEST_RUNNER_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(runnerHelperEnv) == "1" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestConfinedRunnerAccess runs shell commands under the rules a VM runner
// gets and checks that only the declared paths are reachable. Paths through
// a share's ".." stand in for guest-originated lookups handled by libkrun's
// virtio-fs server.
func TestConfinedRunnerAccess(t *testing.T) {
	t.Parallel()
	fd, handled, err := createRuleset()
	if err != nil {
		t.Skipf("Landlock unavailable: %v", err)
	}
	_ = unix.Close(fd)

	base := t.TempDir()
	dirs := map[string]string{}
	for _, name := range []string{"runtime", "lib", "state/microvm/rootfs", "rw", "ro", "home"} {
		dirs[name] = filepath.Join(base, name)
		if err := os.MkdirAll(dirs[name], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string]string{
		filepath.Join(dirs["ro"], "file"):            "ro",
		filepath.Join(dirs["home"], "key"):           "secret",
		filepath.Join(dirs["runtime"], RunnerBinary): "runner",
		filepath.Join(dirs["runtime"], "other-file"): "other",
		filepath.Join(base, "state/docker.img"):      "",
		filepath.Join(base, "state/tmp.img"):         "",
		filepath.Join(base, "state/tmp.img.lock"):    "",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	microvm := filepath.Join(base, "state/microvm")
	for _, name := range []string{"console.log", "runner-probe.log"} {
		if err := os.WriteFile(filepath.Join(microvm, name), []byte("sibling"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := prepareVMLog(filepath.Join(microvm, "vm.log")); err != nil {
		t.Fatal(err)
	}
	consolePipe := consolePipePath(filepath.Join(microvm, "console.log"))
	if err := unix.Mkfifo(consolePipe, 0o600); err != nil {
		t.Fatal(err)
	}
	// A reader keeps the shell's open of the FIFO from blocking, as the
	// console drain does in production.
	pipeReader, err := unix.Open(consolePipe, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(pipeReader) })
	devFile, err := os.CreateTemp("/dev/shm", "jailoc-landlock-")
	if err != nil {
		t.Skipf("create non-listed device file: %v", err)
	}
	devFilePath := devFile.Name()
	if err := devFile.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(devFilePath) })
	if err := os.MkdirAll(filepath.Join(dirs["rw"], "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	outsideSock := filepath.Join(dirs["home"], "agent.sock")
	l, err := net.Listen("unix", outsideSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	cfg := runner.Config{
		RootPath:   dirs["state/microvm/rootfs"],
		RunnerPath: filepath.Join(dirs["runtime"], RunnerBinary),
		LibDir:     dirs["lib"],
		NetSocket:  filepath.Join(base, "state", "nic.sock"),
		VirtioFS: []runner.VirtioFSMount{
			{Tag: "rw", HostPath: dirs["rw"]},
			{Tag: "ro", HostPath: dirs["ro"], ReadOnly: true},
		},
		Disks: []runner.Disk{
			{ID: "docker", HostPath: filepath.Join(base, "state/docker.img")},
			{ID: "tmp", HostPath: filepath.Join(base, "state/tmp.img")},
		},
		ConsoleLog: consolePipe,
		VMLogPath:  filepath.Join(microvm, "vm.log"),
	}
	rules := vmmRules(cfg)

	tests := []struct {
		name   string
		script string
		allow  bool
	}{
		{"read ro share", `cat "$RO/file"`, true},
		{"write ro share", `echo x > "$RO/file"`, false},
		{"create in ro share", `touch "$RO/new"`, false},
		{"write rw share", `echo x > "$RW/a/file"`, true},
		{"rename across rw share dirs", `mkdir -p "$RW/b" && echo y > "$RW/a/mv" && mv "$RW/a/mv" "$RW/b/mv"`, true},
		{"write root fs", `mkdir -p "$ROOT/etc" && echo x > "$ROOT/etc/x"`, true},
		{"write disk", `echo x >> "$DISK"`, true},
		{"write tmp disk", `echo x >> "$TMP_DISK"`, true},
		{"read tmp disk", `cat "$TMP_DISK" >/dev/null`, true},
		{"punch hole in tmp disk", `echo x > "$TMP_DISK" && truncate -s 0 "$TMP_DISK"`, true},
		{"write tmp disk lock file", `echo x >> "$TMP_LOCK"`, false},
		{"create file next to tmp disk", `touch "$BASE/state/tmp.img.new"`, false},
		{"replace tmp disk by rename", `echo x > "$BASE/state/tmp.img.new" ; mv "$BASE/state/tmp.img.new" "$TMP_DISK"`, false},
		{"delete tmp disk", `rm "$TMP_DISK"`, false},
		{"write console pipe", `echo x > "$LOG"`, true},
		{"write vm log as the runner opens it", `echo x > "$VMLOG"`, true},
		{"read vm log", `cat "$VMLOG"`, false},
		{"delete vm log", `rm "$VMLOG"`, false},
		{"create file next to vm log", `touch "$MICROVM/sibling"`, false},
		{"replace vm log by rename", `echo x > "$MICROVM/new" ; mv "$MICROVM/new" "$VMLOG"`, false},
		{"write sibling console log", `echo x >> "$MICROVM/console.log"`, false},
		{"write sibling probe log", `echo x > "$MICROVM/runner-probe.log"`, false},
		{"read sibling console log", `cat "$MICROVM/console.log"`, false},
		{"read outside through share", `cat "$RW/../home/key"`, false},
		{"list outside through share", `ls "$RO/../home"`, false},
		{"create outside through share", `touch "$RW/../home/planted"`, false},
		{"delete outside through root fs", `rm "$ROOT/../../../home/key"`, false},
		{"write state dir", `echo x > "$BASE/state/spec.json"`, false},
		{"read runner", `cat "$RUNNER"`, true},
		{"read other runner directory file", `cat "$RUNNER_OTHER"`, false},
		{"read dynamic loader cache", `cat /etc/ld.so.cache >/dev/null`, true},
		{"read other etc file", `cat /etc/passwd`, false},
		{"write null device", `echo x > /dev/null`, true},
		{"read non-listed device file", `cat "$DEV_FILE"`, false},
	}
	env := append(os.Environ(),
		"RO="+dirs["ro"], "RW="+dirs["rw"], "ROOT="+dirs["state/microvm/rootfs"],
		"DISK="+filepath.Join(base, "state/docker.img"), "TMP_DISK="+filepath.Join(base, "state/tmp.img"),
		"TMP_LOCK="+filepath.Join(base, "state/tmp.img.lock"), "LOG="+cfg.ConsoleLog, "BASE="+base,
		"VMLOG="+cfg.VMLogPath, "MICROVM="+microvm,
		"RUNNER="+cfg.RunnerPath, "RUNNER_OTHER="+filepath.Join(dirs["runtime"], "other-file"),
		"DEV_FILE="+devFilePath,
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out []byte
			err := startConfined(rules, func() error {
				cmd := exec.Command("/bin/sh", "-c", tt.script) //nolint:gosec // G204: fixed test scripts
				cmd.Env = env
				var err error
				out, err = cmd.CombinedOutput()
				return err
			})
			if tt.allow && err != nil {
				t.Fatalf("denied: %v\n%s", err, out)
			}
			if !tt.allow && err == nil {
				t.Fatalf("allowed:\n%s", out)
			}
		})
	}

	t.Run("connect to socket outside state dir", func(t *testing.T) {
		if handled&unix.LANDLOCK_ACCESS_FS_RESOLVE_UNIX == 0 {
			t.Skip("kernel cannot restrict Unix socket connections")
		}
		err := startConfined(rules, func() error {
			c, err := net.Dial("unix", outsideSock)
			if err == nil {
				_ = c.Close()
			}
			return err
		})
		if err == nil {
			t.Fatal("connected to a socket outside the state directory")
		}
	})

	t.Run("proc access follows process domain", func(t *testing.T) {
		outside := exec.Command("/bin/sh", "-c", "sleep 30")
		outside.Env = append(os.Environ(), "JAILOC_PROC_SCOPE=outside")
		if err := outside.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = outside.Process.Kill()
			_ = outside.Wait()
		})

		err := startConfined(rules, func() error {
			cmd := exec.Command("/bin/sh", "-c", `cat /proc/self/status >/dev/null && ! cat "$OUTSIDE_ENV" >/dev/null 2>&1`)
			cmd.Env = append(slices.Clone(env), "OUTSIDE_ENV=/proc/"+strconv.Itoa(outside.Process.Pid)+"/environ")
			return cmd.Run()
		})
		if err != nil {
			t.Fatalf("proc access did not match process domain: %v", err)
		}
	})
}

// TestHandledForABI checks, without needing a Landlock kernel, that the
// ruleset fails closed below ABI 3 (Linux 6.2) and from ABI 3 on handles
// WRITE_FILE and TRUNCATE together: without TRUNCATE, the write grants on the
// log files would not stop the runner from truncating them.
func TestHandledForABI(t *testing.T) {
	t.Parallel()
	const writeAndTruncate = unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE
	tests := []struct {
		name      string
		abi       uintptr
		wantErr   string
		wantIOCTL bool
	}{
		{name: "ABI 0", abi: 0, wantErr: "confining the VM process needs Landlock ABI 3 (Linux 6.2 or later), the kernel has ABI 0"},
		{name: "ABI 1", abi: 1, wantErr: "confining the VM process needs Landlock ABI 3 (Linux 6.2 or later), the kernel has ABI 1"},
		{name: "ABI 2 cannot handle TRUNCATE", abi: 2, wantErr: "confining the VM process needs Landlock ABI 3 (Linux 6.2 or later), the kernel has ABI 2"},
		{name: "ABI 3", abi: 3},
		{name: "ABI 4", abi: 4},
		{name: "ABI 5 adds device ioctls", abi: 5, wantIOCTL: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			handled, err := handledForABI(tt.abi)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("handledForABI(%d) = %#x, %v; want error %q", tt.abi, handled, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("handledForABI(%d): %v", tt.abi, err)
			}
			if handled&writeAndTruncate != writeAndTruncate {
				t.Errorf("handled = %#x, want WRITE_FILE and TRUNCATE", handled)
			}
			if handled&unix.LANDLOCK_ACCESS_FS_REFER == 0 {
				t.Errorf("handled = %#x, want REFER", handled)
			}
			if got := handled&unix.LANDLOCK_ACCESS_FS_IOCTL_DEV != 0; got != tt.wantIOCTL {
				t.Errorf("handled IOCTL_DEV = %v, want %v", got, tt.wantIOCTL)
			}
		})
	}
}

// TestVMMRulesGrantTmpDiskOnly checks, without needing a Landlock kernel,
// that the tmp disk of a workspace VM is reachable through its Disks entry
// alone: read and write on the image file, and no rule covers its state
// directory, the lock file or a sibling.
func TestVMMRulesGrantTmpDiskOnly(t *testing.T) {
	t.Parallel()
	state := filepath.Join(t.TempDir(), "state")
	tmp := TmpDiskPath(state)
	cfg := runner.Config{Disks: []runner.Disk{
		{ID: "docker", HostPath: DockerDiskPath(state)},
		{ID: "tmp", HostPath: tmp},
	}}
	var got []landlockRule
	for _, r := range vmmRules(cfg) {
		if r.path == tmp {
			got = append(got, r)
		}
		if r.path == state || r.path == tmpLockPath(state) {
			t.Errorf("rule %+v covers the state dir or the tmp lock file", r)
		}
	}
	if len(got) != 1 || got[0].access != llRead|llWrite || got[0].optional {
		t.Fatalf("tmp disk rules = %+v, want one mandatory read+write rule", got)
	}
	if got[0].access&unix.LANDLOCK_ACCESS_FS_REFER != 0 || got[0].access&unix.LANDLOCK_ACCESS_FS_REMOVE_FILE != 0 {
		t.Fatalf("tmp disk rule may rename or remove: %#x", got[0].access)
	}
}

// TestVMMRulesGrantLogFilesOnly checks, without needing a Landlock kernel,
// that the runner reaches its vm.log and console pipe through one exact
// write rule each and that no rule covers their directory, so it cannot
// create, read or replace siblings there.
func TestVMMRulesGrantLogFilesOnly(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "microvm")
	cfg := runner.Config{
		VMLogPath:  filepath.Join(dir, "vm.log"),
		ConsoleLog: consolePipePath(filepath.Join(dir, "console.log")),
	}
	rules := vmmRules(cfg)
	for _, path := range []string{cfg.VMLogPath, cfg.ConsoleLog} {
		var got []landlockRule
		for _, r := range rules {
			if r.path == path {
				got = append(got, r)
			}
		}
		if len(got) != 1 || got[0].access != llWrite || got[0].optional {
			t.Errorf("rules for %s = %+v, want one mandatory write rule", path, got)
		}
	}
	for _, r := range rules {
		if r.path == dir {
			t.Errorf("rule %+v covers the log directory", r)
		}
		if r.access&unix.LANDLOCK_ACCESS_FS_MAKE_REG != 0 {
			t.Errorf("rule %+v may create files", r)
		}
	}
}

// TestPrepareVMLog checks that the supervisor creates vm.log before
// confinement as a regular file and leaves its content to the runner's own
// truncating open.
func TestPrepareVMLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := prepareVMLog(""); err != nil {
		t.Fatalf("empty path: %v", err)
	}

	t.Run("creates a private regular file", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(dir, "new.log")
		if err := prepareVMLog(path); err != nil {
			t.Fatal(err)
		}
		st, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, want regular 0600", st.Mode())
		}
	})

	t.Run("keeps an existing log", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(dir, "old.log")
		if err := os.WriteFile(path, []byte("previous run"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := prepareVMLog(path); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path) //nolint:gosec // G304: test temp dir
		if err != nil || string(got) != "previous run" {
			t.Fatalf("content = %q, %v; want it left for the runner to truncate", got, err)
		}
	})

	t.Run("rejects a symlink", func(t *testing.T) {
		t.Parallel()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link.log")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := prepareVMLog(link); err == nil {
			t.Fatal("followed a symlink")
		}
	})

	t.Run("rejects a non-regular file", func(t *testing.T) {
		t.Parallel()
		pipe := filepath.Join(dir, "fifo.log")
		if err := unix.Mkfifo(pipe, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := prepareVMLog(pipe); err == nil {
			t.Fatal("accepted a FIFO")
		}
	})
}

// TestConfinedSpawnerRejectsVsockPorts checks that jailoc's Linux VMM spawner
// refuses any vsock port configuration and grants no Landlock rules for it.
func TestConfinedSpawnerRejectsVsockPorts(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "vsock")
	cfg := runner.Config{VsockPorts: []runner.VsockPort{{Port: 1024, SocketPath: filepath.Join(dir, "agent.sock")}}}
	for _, r := range vmmRules(cfg) {
		if r.path == dir {
			t.Fatalf("vmmRules granted access to vsock dir: %+v", r)
		}
	}
	if _, err := (confinedSpawner{}).Spawn(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "vsock") {
		t.Fatalf("Spawn with VsockPorts = %v, want vsock error", err)
	}
}

// TestConfinedSpawnerResolvesRunnerPath checks that a runner path reached
// through a symlinked directory is resolved before the process starts:
// go-microvm compares the runner path with /proc/PID/exe, which never holds a
// symlink, so an unresolved path makes a live runner look dead.
func TestConfinedSpawnerResolvesRunnerPath(t *testing.T) {
	fd, _, err := createRuleset()
	if err != nil {
		t.Skipf("Landlock unavailable: %v", err)
	}
	_ = unix.Close(fd)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "runtime-link")
	if err := os.Symlink(filepath.Dir(exe), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv(runnerHelperEnv, "1")

	h, err := (confinedSpawner{}).Spawn(context.Background(), runner.Config{RunnerPath: filepath.Join(link, filepath.Base(exe))})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	if !h.IsAlive() {
		t.Fatal("runner started through a symlinked directory is not reported alive")
	}
}

func TestResolveRunnerPath(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realRunner, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Dir(realRunner), linkDir); err != nil {
		t.Fatal(err)
	}
	linkRunner := filepath.Join(base, "runner-link")
	if err := os.Symlink(realRunner, linkRunner); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, path, want string
		wantErr          bool
	}{
		{name: "empty path is left to go-microvm's lookup", path: "", want: ""},
		{name: "plain path", path: realRunner, want: realRunner},
		{name: "symlinked parent", path: filepath.Join(linkDir, filepath.Base(realRunner)), want: realRunner},
		{name: "symlinked file", path: linkRunner, want: realRunner},
		{name: "missing file", path: filepath.Join(base, "missing"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveRunnerPath(tt.path)
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolveRunnerPath(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("resolveRunnerPath(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}
