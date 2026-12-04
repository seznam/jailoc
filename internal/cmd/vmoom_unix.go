//go:build darwin || linux

package cmd

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/seznam/jailoc/internal/vm"
)

const (
	// oomConsoleTail bounds how much of the guest console is scanned for OOM
	// kills.
	oomConsoleTail = 64 << 10
	// oomLogWait bounds the wait for the OOM kill of an agent killed by a
	// signal: the guest's copy of the kernel report can reach the console log
	// after the exit status reaches jailoc.
	oomLogWait = time.Second
)

// oomKillLine matches the line jailoc-guest logs to the console for each
// kernel OOM kill (startOOMLog in internal/guest).
var oomKillLine = regexp.MustCompile(`time=(\S+) level=WARN msg="out of memory: kernel killed a process" pid=(\d+) process=("(?:[^"\\]|\\.)*"|\S+) anon_rss_mib=(\d+)`)

// consoleSnapshot records the existing log files and their sizes at session
// start. File identity preserves the boundary when the console log rotates.
func consoleSnapshot(stateDir string) []os.FileInfo {
	var files []os.FileInfo
	for _, path := range vm.ConsoleLogPaths(stateDir) {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			files = append(files, info)
		}
	}
	return files
}

// oomKills describes the latest OOM kills appended since the snapshot.
func oomKills(stateDir string, snapshot []os.FileInfo) []string {
	paths := vm.ConsoleLogPaths(stateDir)
	var chunks []string
	remaining := int64(oomConsoleTail)
	truncated := false
	for i := len(paths) - 1; i >= 0 && remaining > 0; i-- {
		f, err := os.Open(paths[i]) //nolint:gosec // G304: jailoc-owned state path
		if err != nil {
			continue
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			continue
		}
		var offset int64
		for _, old := range snapshot {
			if os.SameFile(info, old) && info.Size() >= old.Size() {
				offset = old.Size()
				break
			}
		}
		size := info.Size() - offset
		if size > remaining {
			offset += size - remaining
			size = remaining
			truncated = true
		}
		data, err := io.ReadAll(io.NewSectionReader(f, offset, size))
		_ = f.Close()
		if err == nil {
			chunks = append(chunks, string(data))
			remaining -= int64(len(data))
		}
	}
	var b strings.Builder
	for i := len(chunks) - 1; i >= 0; i-- {
		b.WriteString(chunks[i])
	}
	console := b.String()
	if truncated {
		_, console, _ = strings.Cut(console, "\n")
	}
	var kills []string
	for line := range strings.SplitSeq(console, "\n") {
		m := oomKillLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		process := m[3]
		if unquoted, err := strconv.Unquote(process); err == nil {
			process = unquoted
		}
		kills = append(kills, fmt.Sprintf("%s (pid %s, %s MiB)", escapeVisible(process), m[2], m[4]))
	}
	return lastN(kills, failureCauseLines)
}

// sessionOOMKills is oomKills for a session that ended. When the agent was
// killed by a signal it waits oomLogWait for the guest's report.
func sessionOOMKills(stateDir string, snapshot []os.FileInfo, signaled bool) []string {
	if signaled {
		time.Sleep(oomLogWait)
	}
	return oomKills(stateDir, snapshot)
}

// oomNote explains the OOM kills of a session in an error message.
func oomNote(ws string, kills []string) string {
	return fmt.Sprintf("the VM ran out of memory and the kernel killed %s; raise memory of workspace %q or run fewer memory-hungry jobs at once", strings.Join(kills, ", "), ws)
}
