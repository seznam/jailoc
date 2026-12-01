//go:build linux

package vm

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// Records are shaped like the kernel's /proc/PID/stat (proc_pid_stat): field 3
// is the state, field 20 num_threads of the thread group, field 22 the start
// time. In the plain records num_threads is 1; the others change field 20.
func TestParseStat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		stat        string
		wantState   string
		wantThreads uint64
		wantStart   string
		wantErr     bool
	}{
		{"plain", "42 (sleep) S 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 1 0 987654 1000 100 18446744073709551615", "S", 1, "987654", false},
		{"zombie", "42 (true) Z 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 1 0 987654 0 0 18446744073709551615", "Z", 1, "987654", false},
		{"zombie leader with peers", "42 (srv) Z 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 3 0 987654 0 0 18446744073709551615", "Z", 3, "987654", false},
		{"name with spaces and parentheses", "42 (a) b (c) S 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 1 0 555 1000 100 1", "S", 1, "555", false},
		{"no name", "42 S 1", "", 0, "", true},
		{"too few fields", "42 (x) S 1 2", "", 0, "", true},
		{"start time not a number", "42 (x) S 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 1 0 abc 1000 100 1", "", 0, "", true},
		{"thread count not a number", "42 (x) Z 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 x 0 987654 0 0 1", "", 0, "", true},
		{"thread count negative", "42 (x) Z 1 42 42 0 -1 4194560 100 0 0 0 0 0 0 0 20 0 -1 0 987654 0 0 1", "", 0, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseStat([]byte(tt.stat))
			if (err != nil) != tt.wantErr || got.state != tt.wantState || got.threads != tt.wantThreads || got.start != tt.wantStart {
				t.Errorf("parseStat() = %q, %d, %q, %v; want %q, %d, %q (error %v)", got.state, got.threads, got.start, err, tt.wantState, tt.wantThreads, tt.wantStart, tt.wantErr)
			}
		})
	}
}

// A zombie or dead leader is gone only when no other thread of its group is
// left: the group keeps running, and keeps what the VM runner holds, until its
// last thread exits, however long the leader waits to be reaped.
func TestProcStatGone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		state string
		count uint64
		want  bool
	}{
		{"running", "R", 1, false},
		{"sleeping with peers", "S", 4, false},
		{"zombie alone", "Z", 1, true},
		{"dead alone", "X", 1, true},
		{"zombie leader with peers", "Z", 2, false},
		{"dead leader with peers", "X", 5, false},
		{"zombie with no thread count", "Z", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := (procStat{state: tt.state, threads: tt.count}).gone(); got != tt.want {
				t.Errorf("gone() for state %s with %d threads = %v, want %v", tt.state, tt.count, got, tt.want)
			}
		})
	}
}

// waitZombie waits until the kernel reports pid, a child nobody reaps, as a
// zombie: exited, but still in the process table.
func waitZombie(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			t.Fatalf("read stat of child: %v", err)
		}
		if got, err := parseStat(stat); err == nil && got.state == "Z" {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("child %d did not become a zombie", pid)
}

// An exited process that nobody has reaped yet still answers kill(pid, 0),
// but holds nothing: its executable link is gone, and with it everything the
// runner served.
func TestZombieIsNotLive(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start true: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Wait() })
	pid := cmd.Process.Pid
	waitZombie(t, pid)
	if !pidExists(pid) {
		t.Fatalf("kill(%d, 0) failed for a zombie: the premise of this test does not hold", pid)
	}
	if _, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe"); err == nil {
		t.Fatalf("zombie %d still has an executable link", pid)
	}
	if _, err := processIdentity(pid); !errors.Is(err, errProcessGone) {
		t.Errorf("processIdentity(zombie) error = %v, want %v", err, errProcessGone)
	}
	for _, identity := range []string{"", "linux:boot:" + strconv.Itoa(pid) + ":1"} {
		live, err := processLive(pid, identity)
		if err != nil || live {
			t.Errorf("processLive(zombie, %q) = %v, %v; want false", identity, live, err)
		}
	}
}

// A runner that exited but is not reaped is no runner: the earlier VM is gone
// as soon as the kernel has released what the process held.
func TestRunnerAliveZombieRunner(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Wait() })
	pid := cmd.Process.Pid
	dir := t.TempDir()
	writeRunnerState(t, dir, true, pid)
	if err := recordRunnerIdentity(microVMDataDir(dir), pid); err != nil {
		t.Fatal(err)
	}
	if alive, err := RunnerAlive(dir); err != nil || !alive {
		t.Fatalf("RunnerAlive() with a live runner = %v, %v; want true", alive, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitZombie(t, pid)
	if alive, err := RunnerAlive(dir); err != nil || alive {
		t.Errorf("RunnerAlive() with an unreaped runner = %v, %v; want false", alive, err)
	}
}
