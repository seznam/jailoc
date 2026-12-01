//go:build linux || darwin

package vm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
		{"identity recorded before the state is published", func(t *testing.T, d string) {
			if err := os.MkdirAll(microVMDataDir(d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := recordRunnerIdentity(microVMDataDir(d), self); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"identity recorded before the state is published, runner exited", func(t *testing.T, d string) {
			pid := exitedPID(t)
			if err := os.MkdirAll(microVMDataDir(d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(microVMDataDir(d), runnerIdentityFile), []byte(`{"pid":`+itoa(pid)+`,"identity":"x"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"identity of the runner replaced after the state was published", func(t *testing.T, d string) {
			writeRunnerState(t, d, true, exitedPID(t))
			if err := recordRunnerIdentity(microVMDataDir(d), self); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"record without an identity", func(t *testing.T, d string) {
			if err := os.MkdirAll(microVMDataDir(d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(microVMDataDir(d), runnerIdentityFile), []byte(`{"pid":`+itoa(self)+`}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false},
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

// writeSpawnIntentFor writes the spawn intent of a supervisor that has pid and
// identity, in the current boot unless rewriteSpawnBoot changes it.
func writeSpawnIntentFor(t *testing.T, stateDir string, pid int, identity string) {
	t.Helper()
	boot, err := processIdentity(1)
	if err != nil {
		t.Fatalf("processIdentity(1): %v", err)
	}
	if identity == "" {
		if identity, err = processIdentity(pid); err != nil {
			t.Fatalf("processIdentity(%d): %v", pid, err)
		}
	}
	if err := os.MkdirAll(microVMDataDir(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeRecord(microVMDataDir(stateDir), spawnIntentFile, spawnIntent{PID: pid, Identity: identity, Boot: boot}); err != nil {
		t.Fatal(err)
	}
}

func rewriteSpawnBoot(t *testing.T, stateDir, boot string) {
	t.Helper()
	in, err := readRecord[spawnIntent](microVMDataDir(stateDir), spawnIntentFile)
	if err != nil || in == nil {
		t.Fatalf("read spawn intent: %v, %v", in, err)
	}
	in.Boot = boot
	if err := writeRecord(microVMDataDir(stateDir), spawnIntentFile, in); err != nil {
		t.Fatal(err)
	}
}

// A runner that spawned before its identity was recorded leaves only the
// intent: it must not pass for no runner while the supervisor that wrote it
// cannot say how the spawn ended.
func TestRunnerAliveSpawnIntent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		setup     func(t *testing.T, stateDir string)
		want      bool
		wantError string
	}{
		{"spawn in flight", func(t *testing.T, d string) {
			writeSpawnIntentFor(t, d, os.Getpid(), "")
		}, true, ""},
		{"supervisor gone in the same boot", func(t *testing.T, d string) {
			writeSpawnIntentFor(t, d, exitedPID(t), "x")
		}, false, "a runner may still run"},
		{"PID of the supervisor reused", func(t *testing.T, d string) {
			other, err := processIdentity(liveChild(t))
			if err != nil {
				t.Fatal(err)
			}
			writeSpawnIntentFor(t, d, os.Getpid(), other)
		}, false, "a runner may still run"},
		{"supervisor gone before a reboot", func(t *testing.T, d string) {
			writeSpawnIntentFor(t, d, exitedPID(t), "x")
			rewriteSpawnBoot(t, d, "an earlier boot")
		}, false, ""},
		{"supervisor gone, boot not recorded", func(t *testing.T, d string) {
			writeSpawnIntentFor(t, d, exitedPID(t), "x")
			rewriteSpawnBoot(t, d, "")
		}, false, "a runner may still run"},
		{"unreadable intent", func(t *testing.T, d string) {
			if err := os.MkdirAll(microVMDataDir(d), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(microVMDataDir(d), spawnIntentFile), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false, "parse"},
		{"intent left behind by a spawn that recorded its runner", func(t *testing.T, d string) {
			writeSpawnIntentFor(t, d, exitedPID(t), "x")
			if err := os.WriteFile(filepath.Join(microVMDataDir(d), runnerIdentityFile), []byte(`{"pid":`+itoa(exitedPID(t))+`,"identity":"x"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, false, ""},
		{"intent next to the state of a live runner", func(t *testing.T, d string) {
			writeSpawnIntentFor(t, d, exitedPID(t), "x")
			writeRunnerState(t, d, true, os.Getpid())
		}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			tt.setup(t, dir)
			got, err := RunnerAlive(dir)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("RunnerAlive() = %v, %v; want an error containing %q", got, err, tt.wantError)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("RunnerAlive() = %v, %v; want %v", got, err, tt.want)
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
	got, err := readRunnerRecord(dataDir)
	if err != nil || got == nil || got.PID != child || got.Identity != want {
		t.Errorf("recorded identity = %+v, %v; want PID %d identity %q", got, err, child, want)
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

// observingSpawner records what the data directory held while the runner was
// being spawned.
type observingSpawner struct {
	dataDir  string
	pid      int
	err      error
	intent   *spawnIntent
	identity *runnerIdentity
}

func (o *observingSpawner) Spawn(context.Context, runner.Config) (runner.ProcessHandle, error) {
	o.intent, _ = readRecord[spawnIntent](o.dataDir, spawnIntentFile)
	o.identity, _ = readRecord[runnerIdentity](o.dataDir, runnerIdentityFile)
	if o.err != nil {
		return nil, o.err
	}
	return fakeRunner{pid: o.pid}, nil
}

func TestIdentitySpawnerBracketsTheSpawn(t *testing.T) {
	t.Parallel()
	selfID, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name         string
		spawnErr     error
		wantIdentity bool
		wantIntent   bool
	}{
		{"runner started", nil, true, false},
		{"spawn failed", errors.New("no runner binary"), false, false},
		{"runner identity cannot be written", nil, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dataDir := microVMDataDir(t.TempDir())
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			// A record of an earlier runner is gone before the new spawn.
			if err := os.WriteFile(filepath.Join(dataDir, runnerIdentityFile), []byte(`{"pid":1234,"identity":"old"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			next := &observingSpawner{dataDir: dataDir, pid: liveChild(t), err: tt.spawnErr}
			if tt.wantIntent {
				if err := os.Mkdir(filepath.Join(dataDir, runnerIdentityFile+".tmp"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			_, err := identitySpawner{next: next, dataDir: dataDir}.Spawn(context.Background(), runner.Config{})
			if (err != nil) != (tt.spawnErr != nil) {
				t.Fatalf("Spawn() error = %v, want error %v", err, tt.spawnErr)
			}
			if next.intent == nil || next.intent.PID != os.Getpid() || next.intent.Identity != selfID {
				t.Errorf("intent during the spawn = %+v, want this process", next.intent)
			}
			if next.identity != nil {
				t.Errorf("identity during the spawn = %+v, want the earlier record dropped", next.identity)
			}
			intent, err := readRecord[spawnIntent](dataDir, spawnIntentFile)
			if err != nil || (intent != nil) != tt.wantIntent {
				t.Errorf("intent after the spawn = %+v, %v; want recorded %v", intent, err, tt.wantIntent)
			}
			rec, err := readRecord[runnerIdentity](dataDir, runnerIdentityFile)
			if err != nil || (rec != nil) != tt.wantIdentity {
				t.Errorf("identity after the spawn = %+v, %v; want recorded %v", rec, err, tt.wantIdentity)
			}
		})
	}
}

func TestIdentitySpawnerRefusesWithoutIntent(t *testing.T) {
	t.Parallel()
	dataDir := filepath.Join(t.TempDir(), "missing")
	next := &observingSpawner{dataDir: dataDir, pid: os.Getpid()}
	if _, err := (identitySpawner{next: next, dataDir: dataDir}).Spawn(context.Background(), runner.Config{}); err == nil {
		t.Fatal("Spawn() without a place for the intent = nil error, want the spawn refused")
	}
	if next.intent != nil || next.identity != nil {
		t.Error("the runner was spawned without an intent recorded")
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestWaitProcessGone(t *testing.T) {
	t.Parallel()
	live := liveChild(t)
	liveID, err := processIdentity(live)
	if err != nil {
		t.Fatal(err)
	}
	selfID, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		pid      int
		identity string
		wantErr  bool
	}{
		{"live process", live, liveID, true},
		{"live legacy process", live, "", true},
		{"exited process", exitedPID(t), liveID, false},
		{"PID of another process", live, selfID, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := waitProcessGone(tt.pid, tt.identity, 30*time.Millisecond)
			if (err != nil) != tt.wantErr {
				t.Errorf("waitProcessGone() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// The wait returns once the process goes away, long before its bound.
func TestWaitProcessGoneObservesExit(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	id, err := processIdentity(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- waitProcessGone(cmd.Process.Pid, id, time.Minute) }()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("waitProcessGone() = %v, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("waitProcessGone did not return after the process exited")
	}
}
