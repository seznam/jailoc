//go:build linux

package vm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// processIdentity is the boot ID and PID with the start time of the process in clock
// ticks since boot (field 22 of /proc/PID/stat). Both are fixed for the life
// of a process, independent of its name and of the wall clock.
func processIdentity(pid int) (string, error) {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if errors.Is(err, os.ErrNotExist) {
		return "", errProcessGone
	}
	if err != nil {
		return "", fmt.Errorf("read process stat: %w", err)
	}
	start, err := statStartTime(stat)
	if err != nil {
		return "", err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read boot id: %w", err)
	}
	return "linux:" + strings.TrimSpace(string(boot)) + ":" + strconv.Itoa(pid) + ":" + start, nil
}

// statStartTime extracts the start time from a /proc/PID/stat line. The
// command name (field 2) may contain spaces and parentheses, so fields are
// counted from the last closing parenthesis.
func statStartTime(stat []byte) (string, error) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return "", errors.New("parse process stat: no command name")
	}
	// Fields after the name start at field 3 (state); start time is 22.
	fields := strings.Fields(string(stat[end+1:]))
	const startIdx = 22 - 3
	if len(fields) <= startIdx {
		return "", errors.New("parse process stat: too few fields")
	}
	if _, err := strconv.ParseUint(fields[startIdx], 10, 64); err != nil {
		return "", fmt.Errorf("parse process start time: %w", err)
	}
	return fields[startIdx], nil
}
