//go:build linux

package vm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// processIdentity is the boot ID and PID with the start time of the process in clock
// ticks since boot (field 22 of /proc/PID/stat). Both are fixed for the life
// of a process, independent of its name and of the wall clock.
//
// A process that has exited but is not yet reaped (state Z, or X while it is
// removed) keeps its PID and its stat file, yet holds no file descriptors,
// memory or shares any more: it counts as gone. That holds for the whole
// thread group only when the leader is the last thread (procStat.gone): a
// zombie leader whose other threads still run is the live process, and keeps
// its identity.
func processIdentity(pid int) (string, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	// procfs can return ESRCH if the process exits during the read.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", errProcessGone
	}
	if err != nil {
		return "", fmt.Errorf("read process stat: %w", err)
	}
	st, err := parseStat(stat)
	if err != nil {
		return "", err
	}
	if st.gone() {
		return "", errProcessGone
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read boot id: %w", err)
	}
	return "linux:" + strings.TrimSpace(string(boot)) + ":" + strconv.Itoa(pid) + ":" + st.start, nil
}

// procStat holds the fields of /proc/PID/stat that identify a process: the
// state (field 3), num_threads (field 20) and the start time (field 22).
type procStat struct {
	state   string
	threads uint64
	start   string
}

// gone reports whether the process has exited and nothing of its thread group
// is left. A group leader that exited stays a zombie (Z) or dead (X) until it
// is reaped, but num_threads still counts the threads that run on: while there
// are peers, the group holds its descriptors, memory and shares.
func (s procStat) gone() bool {
	return (s.state == "Z" || s.state == "X") && s.threads <= 1
}

// parseStat extracts the state, thread count and start time from a
// /proc/PID/stat line. The command name (field 2) may contain spaces and
// parentheses, so fields are counted from the last closing parenthesis. A
// field that is not a number fails the parse, so that the process is not
// judged on a record that cannot be read.
func parseStat(stat []byte) (procStat, error) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return procStat{}, errors.New("parse process stat: no command name")
	}
	// Fields after the name start at field 3 (state).
	fields := strings.Fields(string(stat[end+1:]))
	const (
		threadsIdx = 20 - 3
		startIdx   = 22 - 3
	)
	if len(fields) <= startIdx {
		return procStat{}, errors.New("parse process stat: too few fields")
	}
	threads, err := strconv.ParseUint(fields[threadsIdx], 10, 64)
	if err != nil {
		return procStat{}, fmt.Errorf("parse process thread count: %w", err)
	}
	if _, err := strconv.ParseUint(fields[startIdx], 10, 64); err != nil {
		return procStat{}, fmt.Errorf("parse process start time: %w", err)
	}
	return procStat{state: fields[0], threads: threads, start: fields[startIdx]}, nil
}
