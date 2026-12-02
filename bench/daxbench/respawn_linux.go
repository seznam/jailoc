//go:build linux

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// respawnCmd restarts a running program with changed flags and
// environment, keeping the rest of its command line, environment and
// working directory: the bench restarts the desktop's Selkies with another
// encoder, port or capture module.
//
//	daxbench respawn [-name selkies] [-log FILE] [-env KEY=VALUE]... [-unenv KEY]... -- [--flag=value...]
//
// Each --flag=value replaces the argument with the same --flag= prefix, or
// is appended. The -- keeps them from being parsed as respawn's own flags.
func respawnCmd(args []string) error {
	fs := flag.NewFlagSet("respawn", flag.ExitOnError)
	name := fs.String("name", "selkies", "base name of the program (argv[0] or a script argument)")
	logPath := fs.String("log", "", "log file of the new process (default /tmp/<name>-respawn.log)")
	var set, unset multiFlag
	fs.Var(&set, "env", "set KEY=VALUE in the environment (repeatable)")
	fs.Var(&unset, "unenv", "remove KEY from the environment (repeatable)")
	_ = fs.Parse(args)
	if *logPath == "" {
		*logPath = "/tmp/" + *name + "-respawn.log"
	}

	pid, argv, env, err := findProcess(*name)
	if err != nil {
		return err
	}
	cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil {
		return fmt.Errorf("working directory of %d: %w", pid, err)
	}
	for _, a := range fs.Args() {
		if !strings.HasPrefix(a, "--") || !strings.Contains(a, "=") {
			return fmt.Errorf("argument %q: want --flag=value", a)
		}
		prefix := a[:strings.Index(a, "=")+1]
		replaced := false
		for i, old := range argv {
			if strings.HasPrefix(old, prefix) {
				argv[i], replaced = a, true
			}
		}
		if !replaced {
			argv = append(argv, a)
		}
	}
	for _, kv := range set {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("-env %q: want KEY=VALUE", kv)
		}
		env = append(withoutKey(env, k), kv)
	}
	for _, k := range unset {
		env = withoutKey(env, k)
	}

	if err := stopProcess(pid); err != nil {
		return err
	}
	logf, err := os.OpenFile(*logPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	defer func() { _ = logf.Close() }()
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // G204: restarts the process's own command line from /proc
	cmd.Env, cmd.Dir, cmd.Stdout, cmd.Stderr = env, cwd, logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", argv[0], err)
	}
	fmt.Printf("respawn: stopped %d, started %d: %s (log %s)\n", pid, cmd.Process.Pid, strings.Join(argv, " "), *logPath)
	return cmd.Process.Release()
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func withoutKey(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// findProcess returns the one process of this user whose argv[0] or a later
// argument (an interpreter's script) has the base name name.
func findProcess(name string) (int, []string, []string, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, nil, nil, fmt.Errorf("list processes: %w", err)
	}
	self := os.Getpid()
	var found []int
	var argv, env []string
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
		match := filepath.Base(args[0]) == name
		if len(args) > 1 && filepath.Base(args[1]) == name {
			match = true
		}
		if !match {
			continue
		}
		rawEnv, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		if err != nil {
			continue // another user's process
		}
		found = append(found, pid)
		argv = args
		env = strings.Split(string(bytes.TrimSuffix(rawEnv, []byte{0})), "\x00")
	}
	switch len(found) {
	case 0:
		return 0, nil, nil, fmt.Errorf("no running %s process of this user", name)
	case 1:
		return found[0], argv, env, nil
	}
	return 0, nil, nil, fmt.Errorf("%d running %s processes (%v); stop the extra ones", len(found), name, found)
}

// stopProcess sends TERM, then KILL after 5 seconds, and waits up to 10
// seconds until pid is gone (or a zombie of another parent).
func stopProcess(pid int) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("stop %d: %w", pid, err)
	}
	start := time.Now()
	killed := false
	for alive(pid) {
		switch waited := time.Since(start); {
		case waited > 10*time.Second:
			return fmt.Errorf("process %d did not exit after KILL", pid)
		case waited > 5*time.Second && !killed:
			_ = syscall.Kill(pid, syscall.SIGKILL) // it may have exited meanwhile
			killed = true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func alive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	i := bytes.LastIndexByte(b, ')')
	return i < 0 || i+2 >= len(b) || b[i+2] != 'Z'
}
