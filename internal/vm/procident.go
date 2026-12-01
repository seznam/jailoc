package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/stacklok/go-microvm/runner"
	"github.com/stacklok/go-microvm/state"
)

// A PID names a process only until it exits; the kernel can hand it to an
// unrelated process afterwards. The supervisor and the runner of a VM
// therefore record an identity next to their PID: a string that stays the
// same for the lifetime of one process and differs for any later process
// with the same PID (processIdentity, platform specific). Checks that act on
// a recorded PID (admission, purge, stopping a supervisor) compare it first.
//
// Records without an identity (written by an older jailoc, or when the
// platform could not read one) keep the PID-existence semantics: they cannot
// be told from the process they name, and treating a possibly running VM as
// gone would drop the shares it still serves. go-microvm's own
// PIDStartTime is not usable instead: it is the wall-clock time of the
// recording, not the start of the process, and a clock step would make a
// live runner look replaced.

// errProcessGone is returned by processIdentity when no process has the PID.
var errProcessGone = errors.New("process does not exist")

// pidExists reports whether a process with pid exists.
func pidExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processLive reports whether pid is still the process that recorded
// identity. An empty identity is a legacy record: any process with the PID
// counts. A process that has exited but is not reaped yet counts for neither
// (processIdentity). An error means the process exists but could not be
// inspected; callers must not treat it as dead.
func processLive(pid int, identity string) (bool, error) {
	if !pidExists(pid) {
		return false, nil
	}
	current, err := processIdentity(pid)
	switch {
	case errors.Is(err, errProcessGone):
		return false, nil
	case err != nil && identity == "":
		return true, nil
	case err != nil:
		return false, fmt.Errorf("inspect process %d: %w", pid, err)
	}
	return identity == "" || current == identity, nil
}

// waitProcessGone waits up to d until pid is no longer the process that
// recorded identity, and fails when it still is. An error that keeps the
// process from being inspected fails the wait at once.
func waitProcessGone(pid int, identity string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		live, err := processLive(pid, identity)
		if err != nil {
			return err
		}
		if !live {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("process %d still runs %s after it was told to stop", pid, d)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// SupervisorAlive reports whether the supervisor that wrote st still runs.
func (s *State) SupervisorAlive() (bool, error) {
	return processLive(s.PID, s.Identity)
}

// runnerIdentityFile in the go-microvm data directory records the identity of
// the runner process, next to the PID go-microvm records in its own state.
//
// spawnIntentFile records, before the runner starts, which process is about
// to start it. The runner's PID is unknown until it exists, and go-microvm
// publishes it only after the spawn returns, so a supervisor that stops
// inside that interval leaves a runner no other record names. The intent
// stands for that runner until the identity record replaces it.
const (
	runnerIdentityFile = "runner-identity.json"
	spawnIntentFile    = "runner-spawn.json"
)

type runnerIdentity struct {
	PID      int    `json:"pid"`
	Identity string `json:"identity"`
}

// spawnIntent names the process that is spawning the runner, and the boot it
// did so in: the identity of PID 1 differs after a reboot, which ends every
// process that was running.
type spawnIntent struct {
	PID      int    `json:"pid"`
	Identity string `json:"identity"`
	Boot     string `json:"boot"`
}

// identitySpawner brackets the spawn of the runner with its records: the
// intent before it starts, the identity right after, before go-microvm learns
// the PID, so the record cannot describe a later process.
//
// A Spawner that returns an error has started no runner that outlives the
// call: both confined spawners and runner.SpawnProcess fail before the runner
// starts or reap what they started. The intent is dropped when the runner is
// known to be gone or its identity has replaced the intent.
type identitySpawner struct {
	next    runner.Spawner
	dataDir string
}

func (s identitySpawner) Spawn(ctx context.Context, cfg runner.Config) (runner.ProcessHandle, error) {
	if err := writeSpawnIntent(s.dataDir); err != nil {
		return nil, fmt.Errorf("record VM runner spawn: %w", err)
	}
	h, err := s.next.Spawn(ctx, cfg)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("spawn VM runner: %w", err), clearSpawnIntent(s.dataDir))
	}
	if err := recordRunnerIdentity(s.dataDir, h.PID()); err != nil && !errors.Is(err, errProcessGone) {
		slog.Warn("could not record the VM runner identity", "pid", h.PID(), "error", err)
		return h, nil // keep the intent until the runner's state can be confirmed
	}
	if err := clearSpawnIntent(s.dataDir); err != nil {
		// The identity record, when written, outranks the intent.
		slog.Warn("could not remove the VM runner spawn intent", "error", err)
	}
	return h, nil
}

// writeSpawnIntent records this process as the spawner of the next runner. It
// first drops the identity record of an earlier runner, so that no record
// but the intent can describe the runner about to start, and it fails when it
// cannot: the spawn must not start a runner nothing records.
func writeSpawnIntent(dataDir string) error {
	identity, err := processIdentity(os.Getpid())
	if err != nil {
		return fmt.Errorf("read own process identity: %w", err)
	}
	// Without a boot witness the intent does not expire with a reboot; that
	// errs on the side of a runner that may run, so the error is not fatal.
	boot, _ := processIdentity(1)
	if err := os.Remove(filepath.Join(dataDir, runnerIdentityFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale runner identity: %w", err)
	}
	return writeRecord(dataDir, spawnIntentFile, spawnIntent{PID: os.Getpid(), Identity: identity, Boot: boot})
}

func clearSpawnIntent(dataDir string) error {
	if err := os.Remove(filepath.Join(dataDir, spawnIntentFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove runner spawn intent: %w", err)
	}
	return nil
}

func recordRunnerIdentity(dataDir string, pid int) error {
	id, err := processIdentity(pid)
	if err != nil {
		return fmt.Errorf("read runner identity: %w", err)
	}
	return writeRecord(dataDir, runnerIdentityFile, runnerIdentity{PID: pid, Identity: id})
}

// writeRecord atomically replaces the file name in dataDir with v as JSON.
func writeRecord(dataDir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode %s: %w", name, err)
	}
	path := filepath.Join(dataDir, name)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// readRecord returns the JSON file name in dataDir as a T, or nil when the
// file does not exist. An unreadable file is an error.
func readRecord[T any](dataDir, name string) (*T, error) {
	root, err := os.OpenRoot(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open runner state directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	return &v, nil
}

// readRunnerRecord returns the identity record of the runner in dataDir, or
// nil when none is recorded or it does not name a process: an identity is
// what makes the record proof of a runner, and PIDs 0 and 1 are never one.
// An unreadable record is an error.
func readRunnerRecord(dataDir string) (*runnerIdentity, error) {
	rec, err := readRecord[runnerIdentity](dataDir, runnerIdentityFile)
	if err != nil || rec == nil || rec.PID <= 1 || rec.Identity == "" {
		return nil, err
	}
	return rec, nil
}

// spawnInterrupted reports whether the spawn intent in dataDir stands for a
// runner that may run. The spawning process still being alive means the spawn
// is in flight. After it is gone the intent expires only with a reboot: the
// runner's PID was never recorded, so no process check can tell that it
// exited, and the error says how to check and clear the intent by hand.
func spawnInterrupted(dataDir string) (bool, error) {
	in, err := readRecord[spawnIntent](dataDir, spawnIntentFile)
	if err != nil || in == nil {
		return false, err
	}
	alive, err := processLive(in.PID, in.Identity)
	if err != nil || alive {
		return alive, err
	}
	if boot, err := processIdentity(1); in.Boot != "" && err == nil && boot != in.Boot {
		return false, nil
	}
	path := filepath.Join(dataDir, spawnIntentFile)
	return false, fmt.Errorf("the supervisor of an earlier start stopped while it started the VM runner, so a runner may still run: look for a process named jailoc-<workspace> (jailoc-builder for the builder) with the host process tools and stop it, then remove %s", path)
}

// RunnerAlive reports whether the VM runner in stateDir still runs. The
// runner keeps the virtio-fs shares of the guest until it exits, also after
// the supervisor that started it is gone. A PID that now belongs to another
// process does not count.
//
// The identity record is written when the runner spawns, before go-microvm
// publishes its state, so a live process it names proves a runner on its
// own. Without such a proof, the state go-microvm records as active decides:
// by its PID alone when the record names another PID or none. With neither
// record, a spawn intent that nothing finished keeps the answer open
// (spawnInterrupted).
func RunnerAlive(stateDir string) (bool, error) {
	dataDir := microVMDataDir(stateDir)
	rec, err := readRunnerRecord(dataDir)
	if err != nil {
		return false, err
	}
	if rec != nil {
		alive, err := processLive(rec.PID, rec.Identity)
		if err != nil || alive {
			return alive, err
		}
	}
	st, err := state.NewManager(dataDir).Load()
	if err != nil {
		return false, fmt.Errorf("read runner state: %w", err)
	}
	if st.Active && st.PID > 1 {
		identity := ""
		if rec != nil && rec.PID == st.PID {
			identity = rec.Identity
		}
		if alive, err := processLive(st.PID, identity); err != nil || alive {
			return alive, err
		}
	}
	if rec != nil {
		return false, nil // the spawn finished: an intent left behind is stale
	}
	return spawnInterrupted(dataDir)
}
