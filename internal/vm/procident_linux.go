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
// memory or shares any more: it counts as gone.
func processIdentity(pid int) (string, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	// procfs can return ESRCH if the process exits during the read.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", errProcessGone
	}
	if err != nil {
		return "", fmt.Errorf("read process stat: %w", err)
	}
	state, start, err := parseStat(stat)
	if err != nil {
		return "", err
	}
	if state == "Z" || state == "X" {
		return "", errProcessGone
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read boot id: %w", err)
	}
	return "linux:" + strings.TrimSpace(string(boot)) + ":" + strconv.Itoa(pid) + ":" + start, nil
}

// parseStat extracts the state (field 3) and the start time (field 22) from
// a /proc/PID/stat line. The command name (field 2) may contain spaces and
// parentheses, so fields are counted from the last closing parenthesis.
func parseStat(stat []byte) (state, start string, err error) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return "", "", errors.New("parse process stat: no command name")
	}
	// Fields after the name start at field 3 (state); start time is 22.
	fields := strings.Fields(string(stat[end+1:]))
	const startIdx = 22 - 3
	if len(fields) <= startIdx {
		return "", "", errors.New("parse process stat: too few fields")
	}
	if _, err := strconv.ParseUint(fields[startIdx], 10, 64); err != nil {
		return "", "", fmt.Errorf("parse process start time: %w", err)
	}
	return fields[0], fields[startIdx], nil
}
