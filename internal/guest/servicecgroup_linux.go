package guest

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// serviceCgroupRoot holds a cgroup per service. A service starts inside its
// cgroup, so every process it starts stays there, also one that moves to
// another process group or session, and stopping or restarting the service
// ends them all. It enables no controllers.
const serviceCgroupRoot = "/sys/fs/cgroup/jailoc.services"

// serviceKillWait is how long kill waits for the processes of a cgroup to be
// gone.
const serviceKillWait = time.Second

// serviceProcs are the processes of a service that is being stopped.
type serviceProcs interface {
	// signal sends sig to them.
	signal(logger *slog.Logger, name string, sig syscall.Signal)
	// alive reports whether any of them is left.
	alive() bool
	// kill ends them at once.
	kill(logger *slog.Logger, name string)
}

// processGroup is the process group of a service that runs without a
// cgroup; processes that left the group are out of reach.
type processGroup int

func (g processGroup) signal(logger *slog.Logger, name string, sig syscall.Signal) {
	signalService(logger, name, int(g), sig)
}

func (g processGroup) alive() bool { return groupAlive(int(g)) }

func (g processGroup) kill(logger *slog.Logger, name string) {
	signalService(logger, name, int(g), syscall.SIGKILL)
}

// serviceCgroup is the cgroup v2 directory of one service.
type serviceCgroup string

// initServiceCgroups creates root and reports whether services can run in
// cgroups below it: it needs cgroup v2 with cgroup.kill (Linux 5.14).
func initServiceCgroups(root string) error {
	if err := os.MkdirAll(root, 0o755); err != nil { //nolint:gosec // G301: cgroup directory, owned by root
		return fmt.Errorf("create %s: %w", root, err)
	}
	if _, err := os.Stat(filepath.Join(root, "cgroup.kill")); err != nil {
		return fmt.Errorf("cgroup.kill: %w", err)
	}
	return nil
}

// open ends what is left of an earlier cgroup, creates a new one and
// returns its directory, for a process to be started into it.
//
// Every start gets a new cgroup: Linux (seen on 6.12) kills at once a
// process cloned into a cgroup whose cgroup.kill was ever written, as it
// compares the kill count of that cgroup with the one of the parent's.
func (c serviceCgroup) open(logger *slog.Logger, name string) (*os.File, error) {
	if c.alive() {
		logger.Warn("service left processes behind, killing", "service", name)
		c.kill(logger, name)
	}
	if err := removeCgroupTree(string(c)); err != nil {
		return nil, fmt.Errorf("remove old cgroup: %w", err)
	}
	if err := os.Mkdir(string(c), 0o755); err != nil { //nolint:gosec // G301: cgroup directory, owned by root
		return nil, fmt.Errorf("create cgroup: %w", err)
	}
	f, err := os.Open(string(c))
	if err != nil {
		return nil, fmt.Errorf("open cgroup: %w", err)
	}
	return f, nil
}

func (c serviceCgroup) signal(logger *slog.Logger, name string, sig syscall.Signal) {
	pids, err := c.pids()
	if err != nil {
		logger.Warn("list service processes", "service", name, "error", err)
		return
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			logger.Warn("signal service", "service", name, "pid", pid, "signal", sig.String(), "error", err)
		}
	}
}

// alive reports whether the cgroup has a process left. A cgroup that is
// gone or cannot be read counts as empty.
func (c serviceCgroup) alive() bool {
	b, err := os.ReadFile(filepath.Join(string(c), "cgroup.events")) //nolint:gosec // G304: cgroup of a validated service name
	if err != nil {
		return false
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if v, ok := bytes.CutPrefix(sc.Bytes(), []byte("populated ")); ok {
			return string(v) != "0"
		}
	}
	return false
}

// kill ends every process in the cgroup and waits briefly for it to empty.
func (c serviceCgroup) kill(logger *slog.Logger, name string) {
	if err := os.WriteFile(filepath.Join(string(c), "cgroup.kill"), []byte("1"), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("kill service cgroup", "service", name, "error", err)
		c.signal(logger, name, syscall.SIGKILL)
	}
	deadline := time.Now().Add(serviceKillWait)
	for c.alive() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.alive() {
		logger.Warn("service processes left after kill", "service", name)
	}
}

// remove deletes the empty cgroup and the cgroups the service created below
// it.
func (c serviceCgroup) remove(logger *slog.Logger, name string) {
	if err := removeCgroupTree(string(c)); err != nil {
		logger.Warn("remove service cgroup", "service", name, "error", err)
	}
}

// removeCgroupTree deletes the cgroup dir and the cgroups below it, deepest
// first: a service may create cgroups of its own (a container runtime does),
// and cgroup.kill ends their processes but leaves their directories, which
// keep dir from being removed. A cgroup that still has processes stays.
func removeCgroupTree(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := removeCgroupTree(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", dir, err)
	}
	return nil
}

// serviceCgroupMaxDepth bounds how deep pids descends into the cgroups a
// service created below its own.
const serviceCgroupMaxDepth = 32

// pids lists the processes of the cgroup and of the cgroups below it, each
// once: a service may run processes in cgroups of its own (a container
// runtime does). A cgroup that vanishes while being read counts as empty.
func (c serviceCgroup) pids() ([]int, error) {
	var pids []int
	seen := map[int]struct{}{}
	if err := collectCgroupPids(string(c), 0, seen, &pids); err != nil {
		return nil, err
	}
	return pids, nil
}

func collectCgroupPids(dir string, depth int, seen map[int]struct{}, pids *[]int) error {
	b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs")) //nolint:gosec // G304: cgroup of a validated service name
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read cgroup.procs: %w", err)
	}
	for f := range bytes.FieldsSeq(b) {
		pid, err := strconv.Atoi(string(f))
		if err != nil || pid <= 0 {
			continue
		}
		if _, dup := seen[pid]; !dup {
			seen[pid] = struct{}{}
			*pids = append(*pids, pid)
		}
	}
	if depth >= serviceCgroupMaxDepth {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := collectCgroupPids(filepath.Join(dir, e.Name()), depth+1, seen, pids); err != nil {
				return err
			}
		}
	}
	return nil
}
