//go:build darwin || linux

package cmd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/vm"
)

func writeSupervisorState(t *testing.T, stateDir string, st vm.State) {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(stateDir), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Supervisor identity: a state whose PID belongs to another process than the
// one that wrote it is not a live VM. The identity "other" never matches a
// real process.
func TestVMAliveSupervisorIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		st   vm.State
		want bool
	}{
		{"legacy state of a live PID", vm.State{PID: os.Getpid(), Ready: true}, true},
		{"PID of another process", vm.State{PID: os.Getpid(), Identity: "other", Ready: true}, false},
		{"PID without a process", vm.State{PID: 0, Identity: "other"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeSupervisorState(t, dir, tt.st)
			got, err := vmAlive(dir)
			if err != nil || got != tt.want {
				t.Errorf("vmAlive() = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

func TestRunningVMIgnoresReusedSupervisorPID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeSupervisorState(t, dir, vm.State{PID: os.Getpid(), Identity: "other", Ready: true})
	st, err := runningVM(dir)
	if err != nil || st != nil {
		t.Errorf("runningVM() = %v, %v; want no VM", st, err)
	}
}

// stopSupervisor must not signal a process that only has the recorded PID.
func TestStopSupervisorSparesReusedPID(t *testing.T) {
	t.Parallel()
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = child.Wait(); close(done) }()
	t.Cleanup(func() { _ = child.Process.Kill(); <-done })

	dir := filepath.Join(t.TempDir(), "vm")
	writeSupervisorState(t, dir, vm.State{PID: child.Process.Pid, Identity: "other", Ready: true})
	if err := stopSupervisor(dir); err != nil {
		t.Fatalf("stopSupervisor: %v", err)
	}
	select {
	case <-done:
		t.Fatal("stopSupervisor signalled a process that is not the supervisor")
	case <-time.After(300 * time.Millisecond):
	}
	if err := syscall.Kill(child.Process.Pid, 0); err != nil {
		t.Errorf("process no longer exists: %v", err)
	}
}
