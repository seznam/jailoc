package guest

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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

func (h *fakeHandle) service() Service { return h.svc }
func (h *fakeHandle) halt() int        { h.halted = true; return 0 }
func (h *fakeHandle) release()         { h.released = true }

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
	pid, err := run.start(Service{Name: "svc", Argv: []string{"/bin/sh", "-c", `echo "$SERVICE_TEST from $(pwd)"; echo err >&2`}}, log)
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
}
