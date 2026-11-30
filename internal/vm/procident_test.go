//go:build linux || darwin

package vm

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stacklok/go-microvm/runner"
	"github.com/stacklok/go-microvm/state"
)

// exitedPID returns the PID of a process that has been started and reaped.
func exitedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run true: %v", err)
	}
	return cmd.Process.Pid
}

// liveChild starts a harmless sleeping process and returns its PID.
func liveChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

func TestProcessLive(t *testing.T) {
	t.Parallel()
	self := os.Getpid()
	selfID, err := processIdentity(self)
	if err != nil {
		t.Fatalf("processIdentity(self): %v", err)
	}
	other := liveChild(t)
	otherID, err := processIdentity(other)
	if err != nil {
		t.Fatalf("processIdentity(child): %v", err)
	}
	if selfID == otherID {
		t.Fatalf("two live processes share identity %q", selfID)
	}
	again, err := processIdentity(self)
	if err != nil || again != selfID {
		t.Fatalf("identity is not stable: %q then %q (%v)", selfID, again, err)
	}

	tests := []struct {
		name     string
		pid      int
		identity string
		want     bool
	}{
		{"matching identity", self, selfID, true},
		{"replaced PID", self, otherID, false},
		{"legacy record without identity", self, "", true},
		{"exited process", exitedPID(t), selfID, false},
		{"exited legacy process", exitedPID(t), "", false},
		{"no PID", 0, selfID, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := processLive(tt.pid, tt.identity)
			if err != nil {
				t.Fatalf("processLive: %v", err)
			}
			if got != tt.want {
				t.Errorf("processLive(%d, %q) = %v, want %v", tt.pid, tt.identity, got, tt.want)
			}
		})
	}
}

func TestStateSupervisorAlive(t *testing.T) {
	t.Parallel()
	selfID, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatalf("processIdentity: %v", err)
	}
	tests := []struct {
		name  string
		state State
		want  bool
	}{
		{"same process", State{PID: os.Getpid(), Identity: selfID}, true},
		{"reused PID", State{PID: os.Getpid(), Identity: selfID + "0"}, false},
		{"state of an older supervisor", State{PID: os.Getpid()}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.state.SupervisorAlive()
			if err != nil || got != tt.want {
				t.Errorf("SupervisorAlive() = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

func writeRunnerState(t *testing.T, stateDir string, active bool, pid int) {
	t.Helper()
	ls, err := state.NewManager(microVMDataDir(stateDir)).LoadAndLock(context.Background())
	if err != nil {
		t.Fatalf("lock runner state: %v", err)
	}
	defer ls.Release()
	ls.State.Active = active
	ls.State.PID = pid
	if err := ls.Save(); err != nil {
		t.Fatalf("save runner state: %v", err)
	}
}

func TestRunnerAlive(t *testing.T) {
	t.Parallel()
	self := os.Getpid()
	tests := []struct {
		name  string
		setup func(t *testing.T, stateDir string)
		want  bool
	}{
		{"recorded identity matches", func(t *testing.T, d string) {
			writeRunnerState(t, d, true, self)
			if err := recordRunnerIdentity(microVMDataDir(d), self); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"PID reused by another process", func(t *testing.T, d string) {
			writeRunnerState(t, d, true, self)
			// An identity read from another process, recorded for this PID.
			other, err := processIdentity(liveChild(t))
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(runnerIdentity{PID: self, Identity: other})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(microVMDataDir(d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(microVMDataDir(d), runnerIdentityFile), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"identity of an earlier runner with another PID", func(t *testing.T, d string) {
			writeRunnerState(t, d, true, self)
			if err := recordRunnerIdentity(microVMDataDir(d), liveChild(t)); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"legacy record without identity", func(t *testing.T, d string) {
			writeRunnerState(t, d, true, self)
		}, true},
		{"runner exited", func(t *testing.T, d string) {
			pid := exitedPID(t)
			writeRunnerState(t, d, true, pid)
			if err := os.WriteFile(filepath.Join(microVMDataDir(d), runnerIdentityFile), []byte(`{"pid":`+itoa(pid)+`,"identity":"x"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"state not active", func(t *testing.T, d string) {
			writeRunnerState(t, d, false, self)
		}, false},
		{"no state", func(*testing.T, string) {}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tt.setup(t, dir)
			got, err := RunnerAlive(dir)
			if err != nil {
				t.Fatalf("RunnerAlive: %v", err)
			}
			if got != tt.want {
				t.Errorf("RunnerAlive() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunnerAliveRejectsUnreadableIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeRunnerState(t, dir, true, os.Getpid())
	if err := os.WriteFile(filepath.Join(microVMDataDir(dir), runnerIdentityFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if alive, err := RunnerAlive(dir); err == nil {
		t.Errorf("RunnerAlive() = %v, nil; want the parse error", alive)
	}
}

// fakeRunner is a spawner whose "runner" is an already running process.
type fakeRunner struct{ pid int }

func (r fakeRunner) Spawn(context.Context, runner.Config) (runner.ProcessHandle, error) {
	return r, nil
}
func (fakeRunner) Stop(context.Context) error { return nil }
func (fakeRunner) IsAlive() bool              { return true }
func (r fakeRunner) PID() int                 { return r.pid }

func TestIdentitySpawnerRecordsRunner(t *testing.T) {
	t.Parallel()
	child := liveChild(t)
	dir := t.TempDir()
	dataDir := microVMDataDir(dir)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	h, err := identitySpawner{next: fakeRunner{pid: child}, dataDir: dataDir}.Spawn(context.Background(), runner.Config{})
	if err != nil || h.PID() != child {
		t.Fatalf("Spawn() = %v, %v", h, err)
	}
	want, err := processIdentity(child)
	if err != nil {
		t.Fatal(err)
	}
	got, err := readRunnerIdentity(dataDir, child)
	if err != nil || got != want {
		t.Errorf("recorded identity = %q, %v; want %q", got, err, want)
	}
}

func TestIdentitySpawnerDropsStaleRecordOnFailure(t *testing.T) {
	t.Parallel()
	dataDir := microVMDataDir(t.TempDir())
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dataDir, runnerIdentityFile)
	if err := os.WriteFile(stale, []byte(`{"pid":1234,"identity":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A PID without a process: the identity cannot be read, and the record of
	// the earlier runner must not remain.
	h, err := identitySpawner{next: fakeRunner{pid: exitedPID(t)}, dataDir: dataDir}.Spawn(context.Background(), runner.Config{})
	if err != nil || h == nil {
		t.Fatalf("Spawn() = %v, %v; a missing identity must not fail the start", h, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale runner identity remains: %v", err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
