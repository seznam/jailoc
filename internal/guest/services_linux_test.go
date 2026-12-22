package guest

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeService drives serviceLoop with a clock that wait advances. Each start
// runs for the next entry of runs (in polls); a negative entry fails the
// start.
type fakeService struct {
	now     time.Time
	runs    []int
	starts  int
	polls   map[int]int
	backoff []time.Duration
	// maxStarts stops the loop at its first wait after this many starts.
	maxStarts int
	// reaped are the PIDs whose process group the loop ended.
	reaped []int
}

func (f *fakeService) loop() serviceLoop {
	f.polls = map[int]int{}
	return serviceLoop{
		name: "svc",
		start: func() (int, error) {
			f.starts++
			if f.runs[f.starts-1] < 0 {
				return 0, errors.New("start failed")
			}
			return f.starts, nil
		},
		running: func(pid int) bool { return f.polls[pid] < f.runs[pid-1] },
		reap:    func(pid int) { f.reaped = append(f.reaped, pid) },
		now:     func() time.Time { return f.now },
		wait: func(_ <-chan struct{}, d time.Duration) bool {
			if f.starts >= f.maxStarts {
				return false
			}
			if d == servicePollEvery {
				f.polls[f.starts]++
			} else {
				f.backoff = append(f.backoff, d)
			}
			f.now = f.now.Add(d)
			return true
		},
	}
}

func TestServiceLoopRestarts(t *testing.T) {
	t.Parallel()
	stable := int(serviceStableAfter / servicePollEvery)
	tests := []struct {
		name string
		runs []int
		want []time.Duration
	}{
		{"exits at once", []int{0, 0, 0, 0}, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}},
		{"failed starts back off too", []int{-1, -1, 0, 0}, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}},
		{"stable run resets the backoff", []int{0, 0, stable, 0}, []time.Duration{time.Second, 2 * time.Second, time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeService{runs: tt.runs, maxStarts: len(tt.runs)}
			f.loop().run(discardLogger(), make(chan struct{}))
			if f.starts != len(tt.runs) {
				t.Errorf("starts = %d, want %d", f.starts, len(tt.runs))
			}
			if !slices.Equal(f.backoff, tt.want) {
				t.Errorf("backoff waits = %v, want %v", f.backoff, tt.want)
			}
			var exited []int
			for pid, run := range tt.runs {
				if run >= 0 {
					exited = append(exited, pid+1)
				}
			}
			if !slices.Equal(f.reaped, exited) {
				t.Errorf("reaped groups = %v, want %v", f.reaped, exited)
			}
		})
	}
}

func TestServiceLoopStopsWhileRunning(t *testing.T) {
	t.Parallel()
	f := &fakeService{runs: []int{1 << 30}, maxStarts: 1}
	f.loop().run(discardLogger(), make(chan struct{}))
	if f.starts != 1 || len(f.backoff) != 0 || len(f.reaped) != 0 {
		t.Errorf("starts = %d, backoff waits = %v, reaped = %v; want one start, no restart and the running group left to halt", f.starts, f.backoff, f.reaped)
	}
}

// fakeHandle records what the manager does with one supervisor.
type fakeHandle struct {
	svc      Service
	halted   bool
	released bool
}

func (h *fakeHandle) service() Service   { return h.svc }
func (h *fakeHandle) halt() serviceProcs { h.halted = true; return nil }
func (h *fakeHandle) release()           { h.released = true }

func TestServiceManager(t *testing.T) {
	t.Parallel()
	envFile := filepath.Join(t.TempDir(), "env")
	var launched []*fakeHandle
	m := newServiceManager(discardLogger(), func(s Service) serviceHandle {
		h := &fakeHandle{svc: s}
		launched = append(launched, h)
		return h
	})
	names := func(hs []*fakeHandle) []string {
		var out []string
		for _, h := range hs {
			out = append(out, h.svc.Name+":"+strings.Join(h.svc.Argv, " "))
		}
		return out
	}

	a := Service{Name: "a", Argv: []string{"a"}}
	b := Service{Name: "b", Argv: []string{"b"}}
	if err := m.set([]Service{a, b}); err != nil {
		t.Fatalf("set: %v", err)
	}
	m.poll(envFile)
	if len(launched) != 0 {
		t.Fatalf("launched %v before the secrets arrived", names(launched))
	}
	if err := os.WriteFile(envFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.poll(envFile)
	if got, want := names(launched), []string{"a:a", "b:b"}; !slices.Equal(got, want) {
		t.Fatalf("launched %v, want %v", got, want)
	}
	m.poll(envFile)
	if len(launched) != 2 {
		t.Fatalf("a second poll launched again: %v", names(launched))
	}

	if err := m.set([]Service{{Name: "bad/name", Argv: []string{"x"}}}); err == nil {
		t.Fatal("set accepted an invalid service")
	}
	if launched[0].halted || launched[1].halted {
		t.Fatal("a rejected set stopped services")
	}

	// a removed, b changed, c added.
	b2 := Service{Name: "b", Argv: []string{"b", "--new"}}
	c := Service{Name: "c", Argv: []string{"c"}}
	if err := m.set([]Service{b2, c}); err != nil {
		t.Fatalf("set: %v", err)
	}
	if !launched[0].halted || !launched[0].released || !launched[1].halted || !launched[1].released {
		t.Errorf("removed and changed services not stopped: a halted=%v released=%v, b halted=%v released=%v",
			launched[0].halted, launched[0].released, launched[1].halted, launched[1].released)
	}
	if got, want := names(launched[2:]), []string{"b:b --new", "c:c"}; !slices.Equal(got, want) {
		t.Fatalf("launched %v, want %v", got, want)
	}

	// Unchanged services keep running.
	if err := m.set([]Service{b2, c}); err != nil {
		t.Fatalf("set: %v", err)
	}
	if len(launched) != 4 || launched[2].halted || launched[3].halted {
		t.Fatalf("an unchanged set restarted services: %v", names(launched))
	}

	m.stop()
	if !launched[2].halted || !launched[3].halted {
		t.Error("stop left services running")
	}
	m.stop()
}

func TestServiceRunStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Stands in for jailoc-guest: drops "run -C DIR --" and runs the rest.
	self := filepath.Join(dir, "guest")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nshift 4\nexec \"$@\"\n"), 0o700); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "svc.log")
	log := newRotatingLog(logPath, serviceLogMax, nil)
	t.Cleanup(func() { _ = log.Close() })
	run := serviceRun{self: self, env: []string{"PATH=/usr/bin:/bin", "SERVICE_TEST=hello"}, dir: dir}
	pid, _, err := run.start(discardLogger(), Service{Name: "svc", Argv: []string{"/bin/sh", "-c", `echo "$SERVICE_TEST from $(pwd)"; echo err >&2`}}, log)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	want := "hello from " + dir + "\nerr\n"
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(logPath) //nolint:gosec // G304: test path
		if string(b) == want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log = %q, want %q", b, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The service leads its own process group.
	if pgid, err := syscall.Getpgid(pid); err == nil && pgid != pid {
		t.Errorf("process group = %d, want the service's own (%d)", pgid, pid)
	}
}

func TestLiveStateApplyServices(t *testing.T) {
	t.Parallel()
	envFile := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(envFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var launched []string
	m := newServiceManager(discardLogger(), func(s Service) serviceHandle {
		launched = append(launched, s.Name)
		return &fakeHandle{svc: s}
	})
	m.poll(envFile)
	caSet := false
	state := &liveState{
		logger:    discardLogger(),
		hostPorts: map[uint16]func(){},
		setCA:     func(string) error { caSet = true; return nil },
		setHosts:  func([]uint16) {},
		services:  m,
	}

	bad := []Service{{Name: "a"}}
	if err := state.apply(Reload{Services: &bad}); err == nil || !strings.Contains(err.Error(), "no program") {
		t.Fatalf("apply error = %v, want the invalid service rejected", err)
	}
	if caSet {
		t.Error("a reload with invalid services applied other settings first")
	}

	if err := state.apply(Reload{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(launched) != 0 {
		t.Fatalf("a reload without services launched %v", launched)
	}
	next := []Service{{Name: "orca", Argv: []string{"orca-serve"}}}
	if err := state.apply(Reload{Services: &next}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !slices.Equal(launched, []string{"orca"}) {
		t.Fatalf("launched %v, want [orca]", launched)
	}
	orca := m.running["orca"].(*fakeHandle)

	// The same list again keeps the service running.
	if err := state.apply(Reload{Services: &next}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if orca.halted || len(launched) != 1 {
		t.Fatalf("an unchanged reload restarted the service (halted=%v, launched %v)", orca.halted, launched)
	}

	// An empty list, as a reload sends when the last service is removed,
	// stops it.
	none := []Service{}
	if err := state.apply(Reload{Services: &none}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !orca.halted || len(m.running) != 0 {
		t.Fatalf("an empty service list left the service running (halted=%v, running %d)", orca.halted, len(m.running))
	}
}

// pidHandle is a halted supervisor whose service still runs as pid.
type pidHandle struct {
	svc Service
	pid int
}

func (h pidHandle) service() Service   { return h.svc }
func (h pidHandle) halt() serviceProcs { return processGroup(h.pid) }
func (h pidHandle) release()           {}

// TestStopServicesWaitsForGroup checks that stopServices gives the whole
// process group the TERM grace period, not only its leader: here the leader
// exits on TERM at once while its child takes a while to clean up.
func TestStopServicesWaitsForGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	done := filepath.Join(dir, "done")
	ready := filepath.Join(dir, "ready")
	child := `trap 'sleep 1; echo ok > "$DONE"; exit 0' TERM; touch "$READY"; while :; do sleep 0.1; done`
	cmd := exec.Command("/bin/sh", "-c", `/bin/sh -c "$CHILD" & wait`)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "CHILD=" + child, "DONE=" + done, "READY=" + ready}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Reap the leader as the guest's reaper would.
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	stopServices(discardLogger(), []serviceHandle{pidHandle{svc: Service{Name: "svc"}, pid: cmd.Process.Pid}}, 5*time.Second, nil)
	if b, err := os.ReadFile(done); err != nil || string(b) != "ok\n" { //nolint:gosec // G304: test path
		t.Fatalf("child cleanup = %q, %v; want it to finish before SIGKILL", b, err)
	}
	if took := time.Since(start); took >= 5*time.Second {
		t.Errorf("stopServices took %s, want it to return once the group is gone", took)
	}
	if groupAlive(cmd.Process.Pid) {
		t.Error("process group still alive after stopServices")
	}
}

// TestServiceRunStartUsesEnvFile checks that the wrapper of a service starts
// with EnvFile merged in, so the program is looked up on its PATH.
func TestServiceRunStartUsesEnvFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self := filepath.Join(dir, "guest")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nshift 4\nexec \"$@\"\n"), 0o700); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "mytool"), []byte("#!/bin/sh\necho \"found $FROM_ENV_FILE\"\n"), 0o700); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	envFile := filepath.Join(dir, "env")
	if err := os.WriteFile(envFile, []byte("PATH="+bin+":/usr/bin:/bin\nFROM_ENV_FILE=yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "svc.log")
	log := newRotatingLog(logPath, serviceLogMax, nil)
	t.Cleanup(func() { _ = log.Close() })
	run := serviceRun{self: self, env: []string{"PATH=/usr/bin:/bin"}, envFile: envFile, dir: dir}
	if _, _, err := run.start(discardLogger(), Service{Name: "svc", Argv: []string{"mytool"}}, log); err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(logPath) //nolint:gosec // G304: test path
		if string(b) == "found yes\n" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("log = %q, want the program found on the PATH of the env file", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testCgroupRoot creates a cgroup for the test below the cgroup v2 root, or
// skips the test where it cannot (not root, no cgroup v2).
func testCgroupRoot(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root to create cgroups")
	}
	root := filepath.Join("/sys/fs/cgroup", "jailoc-test-"+strconv.Itoa(os.Getpid())+"-"+t.Name())
	if err := initServiceCgroups(root); err != nil {
		t.Skipf("no cgroup v2 with cgroup.kill: %v", err)
	}
	t.Cleanup(func() {
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.IsDir() {
				cg := serviceCgroup(filepath.Join(root, e.Name()))
				cg.kill(discardLogger(), e.Name())
				_ = removeCgroupTree(string(cg))
			}
		}
		_ = os.Remove(root)
	})
	return root
}

// waitPID waits for path to hold a PID other than not and returns it.
func waitPID(t *testing.T, path string, not int) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(path) //nolint:gosec // G304: test path
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid != not {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s holds %q, want a new PID", path, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// processGone waits up to d for pid to exit (or be a zombie).
func processGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !leaderRunning(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServiceCgroupEndsDetachedChildren checks that a service whose launcher
// dies leaves no process behind, also one in its own session that would keep
// a port, before it starts again, and that stopping it ends the restarted
// one too and removes its cgroup.
func TestServiceCgroupEndsDetachedChildren(t *testing.T) {
	t.Parallel()
	root := testCgroupRoot(t)
	dir := t.TempDir()
	self := filepath.Join(dir, "guest")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nshift 4\nexec \"$@\"\n"), 0o700); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	launcherPID, childPID := filepath.Join(dir, "launcher"), filepath.Join(dir, "child")
	// The child moves to a session of its own, like a Node child started with
	// detached: true, and ignores TERM.
	script := `echo $$ > "$LAUNCHER"; setsid sh -c 'trap "" TERM; echo $$ > "$CHILD"; while :; do sleep 0.1; done' & wait`
	svc := Service{Name: "svc", Argv: []string{"/bin/sh", "-c", script}}
	run := serviceRun{self: self, env: []string{"PATH=/usr/bin:/bin", "LAUNCHER=" + launcherPID, "CHILD=" + childPID}, dir: dir, cgroupRoot: root}
	log := newRotatingLog(filepath.Join(dir, "svc.log"), serviceLogMax, nil)
	s := startServiceSupervisor(discardLogger(), svc, run, log)
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			stopServices(discardLogger(), []serviceHandle{s}, time.Second, nil)
		}
	})

	launcher := waitPID(t, launcherPID, 0)
	child := waitPID(t, childPID, 0)
	if sid, err := unix.Getsid(child); err != nil || sid == launcher {
		t.Fatalf("child session = %d, %v; want one of its own", sid, err)
	}
	if err := syscall.Kill(launcher, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if !processGone(child, 5*time.Second) {
		t.Fatal("the detached child outlived its launcher")
	}
	// The supervisor starts the service again after its backoff.
	waitPID(t, launcherPID, launcher)
	next := waitPID(t, childPID, child)

	stopServices(discardLogger(), []serviceHandle{s}, 500*time.Millisecond, nil)
	stopped = true
	if !processGone(next, time.Second) {
		t.Error("the child of the restarted service outlived stopServices")
	}
	if _, err := os.Stat(string(run.cgroup(svc))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("service cgroup left after stop: %v", err)
	}
}

// TestServiceCgroupRemovesNestedCgroups checks that cgroups a service created
// below its own, emptied by cgroup.kill but still there, keep neither the
// next start nor the removal of the service from removing its cgroup.
func TestServiceCgroupRemovesNestedCgroups(t *testing.T) {
	t.Parallel()
	root := testCgroupRoot(t)
	cg := serviceCgroup(filepath.Join(root, "svc"))
	f, err := cg.open(discardLogger(), "svc")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = f.Close()
	if err := os.MkdirAll(filepath.Join(string(cg), "a", "b"), 0o755); err != nil { //nolint:gosec // G301: test cgroup
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(string(cg), "c"), 0o755); err != nil { //nolint:gosec // G301: test cgroup
		t.Fatal(err)
	}
	f, err = cg.open(discardLogger(), "svc")
	if err != nil {
		t.Fatalf("open over nested cgroups: %v", err)
	}
	_ = f.Close()
	if err := os.Mkdir(filepath.Join(string(cg), "d"), 0o755); err != nil { //nolint:gosec // G301: test cgroup
		t.Fatal(err)
	}
	cg.remove(discardLogger(), "svc")
	if _, err := os.Stat(string(cg)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("service cgroup left after remove: %v", err)
	}
}

// TestServiceCgroupPidsIncludesNested checks that pids lists the processes of
// cgroups below the service cgroup too, once each, and tolerates a cgroup
// without cgroup.procs (one that vanished). Plain directories and files stand
// in for the cgroup filesystem, so it needs no root.
func TestServiceCgroupPidsIncludesNested(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(dir, procs string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: test directory
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(procs), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(root, "10\n11\n")
	write(filepath.Join(root, "a"), "12\n11\n")
	write(filepath.Join(root, "a", "b"), "13\n")
	if err := os.Mkdir(filepath.Join(root, "gone"), 0o755); err != nil { //nolint:gosec // G301: test directory
		t.Fatal(err)
	}
	pids, err := serviceCgroup(root).pids()
	if err != nil {
		t.Fatalf("pids: %v", err)
	}
	slices.Sort(pids)
	if want := []int{10, 11, 12, 13}; !slices.Equal(pids, want) {
		t.Errorf("pids = %v, want %v", pids, want)
	}
}

// TestServiceOutputDrainedOnStop checks that stopping a service keeps what
// it wrote last: release waits for the output to reach the log before it
// closes it, also for output of a process that left the process group (no
// cgroup here), and closes an output that stays open after serviceDrainWait.
func TestServiceOutputDrainedOnStop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self := filepath.Join(dir, "guest")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nshift 4\nexec \"$@\"\n"), 0o700); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	childPID := filepath.Join(dir, "child")
	// The child leaves the process group, so stopping the service does not
	// reach it; it writes after the stop and then keeps the output open.
	script := `setsid sh -c 'trap "" TERM; echo $$ > "$CHILD"; sleep 0.3; echo late; exec sleep 30' & wait`
	svc := Service{Name: "svc", Argv: []string{"/bin/sh", "-c", script}}
	run := serviceRun{self: self, env: []string{"PATH=/usr/bin:/bin", "CHILD=" + childPID}, dir: dir}
	logPath := filepath.Join(dir, "svc.log")
	s := startServiceSupervisor(discardLogger(), svc, run, newRotatingLog(logPath, serviceLogMax, nil))
	child := waitPID(t, childPID, 0)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

	s.mu.Lock()
	outputs := slices.Clone(s.outputs)
	s.mu.Unlock()
	began := time.Now()
	stopServices(discardLogger(), []serviceHandle{s}, time.Second, nil)
	if took := time.Since(began); took > serviceDrainWait+2*time.Second {
		t.Errorf("stopServices took %v with an output held open", took)
	}
	b, _ := os.ReadFile(logPath) //nolint:gosec // G304: test path
	if !strings.Contains(string(b), "late") {
		t.Errorf("log = %q, want the output written after the stop", b)
	}
	if len(outputs) != 1 || !outputs[0].finished() {
		t.Error("output held open by the child was not closed")
	}
}

// slowRelease is a halted supervisor whose release waits for output held
// open.
type slowRelease struct {
	svc  Service
	wait time.Duration
}

func (h slowRelease) service() Service   { return h.svc }
func (h slowRelease) halt() serviceProcs { return nil }
func (h slowRelease) release()           { time.Sleep(h.wait) }

// TestStopServicesReleasesTogether checks that the output waits of the
// stopped services overlap, so stopping many services stays within the
// shutdown budget.
func TestStopServicesReleasesTogether(t *testing.T) {
	t.Parallel()
	const wait = 300 * time.Millisecond
	handles := []serviceHandle{
		slowRelease{Service{Name: "a"}, wait},
		slowRelease{Service{Name: "b"}, wait},
		slowRelease{Service{Name: "c"}, wait},
	}
	began := time.Now()
	stopServices(discardLogger(), handles, time.Second, nil)
	if took := time.Since(began); took >= 2*wait {
		t.Errorf("stopServices took %v, want the releases to overlap (about %v)", took, wait)
	}
}

// TestShutdownBudgetLeavesDockerTime checks that stopping the services and
// the desktop together, at their slowest, leaves dockerd part of
// ShutdownBudget to stop its containers.
func TestShutdownBudgetLeavesDockerTime(t *testing.T) {
	t.Parallel()
	// Halting a supervisor may wait for a kill in progress, then TERM, the
	// kill of what is left and the output drain; the services run them
	// together, so many services take no longer than one.
	services := serviceKillWait + serviceTermWait + serviceKillWait + serviceDrainWait
	slowest := max(services, desktopTermWait)
	if left := ShutdownBudget - slowest; left < 5*time.Second {
		t.Errorf("dockerd gets %v of the %v shutdown budget after services and desktop (%v), want at least 5s", left, ShutdownBudget, slowest)
	}
}

// slowHalt is a supervisor whose halt waits for a kill in progress.
type slowHalt struct {
	svc  Service
	wait time.Duration
}

func (h slowHalt) service() Service   { return h.svc }
func (h slowHalt) halt() serviceProcs { time.Sleep(h.wait); return nil }
func (h slowHalt) release()           {}

// TestStopServicesHaltsTogether checks that the supervisors are halted at
// once, not one after the other.
func TestStopServicesHaltsTogether(t *testing.T) {
	t.Parallel()
	const wait = 300 * time.Millisecond
	handles := []serviceHandle{
		slowHalt{Service{Name: "a"}, wait},
		slowHalt{Service{Name: "b"}, wait},
		slowHalt{Service{Name: "c"}, wait},
	}
	began := time.Now()
	stopServices(discardLogger(), handles, time.Second, nil)
	if took := time.Since(began); took >= 2*wait {
		t.Errorf("stopServices took %v, want the halts to overlap (about %v)", took, wait)
	}
}

// TestServiceSurvivesLogFailure checks that a service whose log cannot be
// written keeps running: its output must stay read, or its next write would
// end it with SIGPIPE.
func TestServiceSurvivesLogFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self := filepath.Join(dir, "guest")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nshift 4\nexec \"$@\"\n"), 0o700); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	mark := filepath.Join(dir, "done")
	script := `for i in 1 2 3 4 5; do echo line $i; sleep 0.05; done; echo ok > "$MARK"`
	run := serviceRun{self: self, env: []string{"PATH=/usr/bin:/bin", "MARK=" + mark}, dir: dir}
	log := newRotatingLog(filepath.Join(dir, "svc.log"), serviceLogMax, func(string) error { return errors.New("chown refused") })
	t.Cleanup(func() { _ = log.Close() })
	pid, _, err := run.start(discardLogger(), Service{Name: "svc", Argv: []string{"/bin/sh", "-c", script}}, log)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !processGone(pid, 5*time.Second) {
		t.Fatal("the service did not finish")
	}
	if _, err := os.Stat(mark); err != nil {
		t.Error("the service did not reach its end: a failing log ended it")
	}
}

// TestServiceRestartClosesOrphanOutput checks that a service without a
// cgroup, whose launcher leaves a process behind that holds its output,
// does not keep one output per start: the next start closes the old one.
func TestServiceRestartClosesOrphanOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	self := filepath.Join(dir, "guest")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nshift 4\nexec \"$@\"\n"), 0o700); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	childPID := filepath.Join(dir, "child")
	// The launcher exits at once; its child, in a session of its own, keeps
	// the output open.
	script := `setsid sh -c 'trap "" TERM; echo $$ >> "$CHILD"; exec sleep 30' &`
	svc := Service{Name: "svc", Argv: []string{"/bin/sh", "-c", script}}
	run := serviceRun{self: self, env: []string{"PATH=/usr/bin:/bin", "CHILD=" + childPID}, dir: dir}
	s := startServiceSupervisor(discardLogger(), svc, run, newRotatingLog(filepath.Join(dir, "svc.log"), serviceLogMax, nil))
	t.Cleanup(func() {
		stopServices(discardLogger(), []serviceHandle{s}, 100*time.Millisecond, nil)
		b, _ := os.ReadFile(childPID) //nolint:gosec // G304: test path
		for f := range strings.FieldsSeq(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	first := waitPID(t, childPID, 0)
	var old *serviceOutput
	deadline := time.Now().Add(5 * time.Second)
	for old == nil {
		s.mu.Lock()
		if len(s.outputs) == 1 {
			old = s.outputs[0]
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("no output recorded for the first start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The second start comes after serviceBackoffMin.
	deadline = time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(childPID) //nolint:gosec // G304: test path
		if len(strings.Fields(string(b))) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the service was not started again")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !old.finished() {
		t.Errorf("the output of the first start (child %d) is still open after the restart", first)
	}
	s.mu.Lock()
	n := len(s.outputs)
	s.mu.Unlock()
	if n != 1 {
		t.Errorf("%d outputs kept, want only the current start's", n)
	}
}

// stubbornProcs are service processes that ignore TERM and end on kill.
type stubbornProcs struct{ killed atomic.Bool }

func (p *stubbornProcs) signal(*slog.Logger, string, syscall.Signal) {}
func (p *stubbornProcs) alive() bool                                 { return !p.killed.Load() }
func (p *stubbornProcs) kill(*slog.Logger, string)                   { p.killed.Store(true) }

// stubbornHandle is a halted supervisor whose service ignores TERM.
type stubbornHandle struct {
	svc   Service
	procs *stubbornProcs
}

func (h stubbornHandle) service() Service   { return h.svc }
func (h stubbornHandle) halt() serviceProcs { return h.procs }
func (h stubbornHandle) release()           {}

// TestStopServicesInterrupted checks that a pending shutdown ends the TERM
// wait of a reload at once and kills what is left.
func TestStopServicesInterrupted(t *testing.T) {
	t.Parallel()
	procs := &stubbornProcs{}
	var interrupted atomic.Bool
	time.AfterFunc(100*time.Millisecond, func() { interrupted.Store(true) })
	began := time.Now()
	stopServices(discardLogger(), []serviceHandle{stubbornHandle{Service{Name: "svc"}, procs}}, 10*time.Second, interrupted.Load)
	if took := time.Since(began); took >= 5*time.Second {
		t.Errorf("stopServices took %v after the shutdown was requested, want it to stop waiting for TERM", took)
	}
	if !procs.killed.Load() {
		t.Error("an interrupted stop left the service running")
	}
}

// TestServiceManagerShutdownDuringReload checks that a reload that meets a
// requested shutdown stops the services it replaces but starts nothing, so
// the shutdown does not wait for services about to be stopped again.
func TestServiceManagerShutdownDuringReload(t *testing.T) {
	t.Parallel()
	envFile := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(envFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var launched []*fakeHandle
	m := newServiceManager(discardLogger(), func(s Service) serviceHandle {
		h := &fakeHandle{svc: s}
		launched = append(launched, h)
		return h
	})
	var shutdown atomic.Bool
	m.interrupted = shutdown.Load
	if err := m.set([]Service{{Name: "a", Argv: []string{"a"}}}); err != nil {
		t.Fatal(err)
	}
	m.poll(envFile)
	shutdown.Store(true)
	if err := m.set([]Service{{Name: "a", Argv: []string{"a", "--new"}}, {Name: "b", Argv: []string{"b"}}}); err != nil {
		t.Fatal(err)
	}
	if len(launched) != 1 || !launched[0].halted || !launched[0].released {
		t.Errorf("launched %d services, the replaced one halted=%v released=%v; want it stopped and nothing started", len(launched), launched[0].halted, launched[0].released)
	}
}
