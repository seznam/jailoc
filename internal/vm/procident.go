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
// counts. An error means the process exists but could not be inspected;
// callers must not treat it as dead.
func processLive(pid int, identity string) (bool, error) {
	if !pidExists(pid) {
		return false, nil
	}
	if identity == "" {
		return true, nil
	}
	current, err := processIdentity(pid)
	switch {
	case errors.Is(err, errProcessGone):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("inspect process %d: %w", pid, err)
	}
	return current == identity, nil
}

// SupervisorAlive reports whether the supervisor that wrote st still runs.
func (s *State) SupervisorAlive() (bool, error) {
	return processLive(s.PID, s.Identity)
}

// runnerIdentityFile in the go-microvm data directory records the identity of
// the runner process, next to the PID go-microvm records in its own state.
const runnerIdentityFile = "runner-identity.json"

type runnerIdentity struct {
	PID      int    `json:"pid"`
	Identity string `json:"identity"`
}

// identitySpawner records the identity of the runner right after it started,
// before go-microvm learns its PID, so the record cannot describe a later
// process.
type identitySpawner struct {
	next    runner.Spawner
	dataDir string
}

func (s identitySpawner) Spawn(ctx context.Context, cfg runner.Config) (runner.ProcessHandle, error) {
	h, err := s.next.Spawn(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("spawn VM runner: %w", err)
	}
	if err := recordRunnerIdentity(s.dataDir, h.PID()); err != nil {
		// Without it the runner counts as a legacy record: its PID alone
		// decides whether it is alive, which errs on the side of alive.
		slog.Warn("could not record the VM runner identity", "pid", h.PID(), "error", err)
	}
	return h, nil
}

func recordRunnerIdentity(dataDir string, pid int) error {
	path := filepath.Join(dataDir, runnerIdentityFile)
	// A record of an earlier runner must not survive a failure below: its
	// identity would not match this runner.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale runner identity: %w", err)
	}
	id, err := processIdentity(pid)
	if err != nil {
		return fmt.Errorf("read runner identity: %w", err)
	}
	data, err := json.Marshal(runnerIdentity{PID: pid, Identity: id})
	if err != nil {
		return fmt.Errorf("encode runner identity: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write runner identity: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write runner identity: %w", err)
	}
	return nil
}

// readRunnerIdentity returns the identity recorded for pid, or "" when none
// is recorded for that PID.
func readRunnerIdentity(dataDir string, pid int) (string, error) {
	root, err := os.OpenRoot(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("open runner state directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(runnerIdentityFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read runner identity: %w", err)
	}
	var rec runnerIdentity
	if err := json.Unmarshal(data, &rec); err != nil {
		return "", fmt.Errorf("parse runner identity: %w", err)
	}
	if rec.PID != pid {
		return "", nil
	}
	return rec.Identity, nil
}

// RunnerAlive reports whether the VM runner that go-microvm records as
// active for the VM in stateDir still runs. The runner keeps the virtio-fs
// shares of the guest until it exits, also after the supervisor that started
// it is gone. A PID that now belongs to another process does not count.
func RunnerAlive(stateDir string) (bool, error) {
	dataDir := microVMDataDir(stateDir)
	st, err := state.NewManager(dataDir).Load()
	if err != nil {
		return false, fmt.Errorf("read runner state: %w", err)
	}
	if !st.Active || st.PID <= 1 {
		return false, nil
	}
	identity, err := readRunnerIdentity(dataDir, st.PID)
	if err != nil {
		return false, err
	}
	return processLive(st.PID, identity)
}
