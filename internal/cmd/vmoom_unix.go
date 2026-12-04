//go:build darwin || linux

package cmd

import (
	"fmt"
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
	// oomClockSlack is how far before the session start an OOM kill still
	// counts: the guest clock lags the host's for up to half a minute after
	// the host sleeps.
	oomClockSlack = time.Minute
	// oomLogWait bounds the wait for the OOM kill of an agent killed by a
	// signal: the guest's copy of the kernel report can reach the console log
	// after the exit status reaches jailoc.
	oomLogWait = time.Second
	// oomLogPoll is how often the console log is read during oomLogWait.
	oomLogPoll = 100 * time.Millisecond
)

// oomKillLine matches the line jailoc-guest logs to the console for each
// kernel OOM kill (startOOMLog in internal/guest).
var oomKillLine = regexp.MustCompile(`time=(\S+) level=WARN msg="out of memory: kernel killed a process" pid=(\d+) process=("(?:[^"\\]|\\.)*"|\S+) anon_rss_mib=(\d+)`)

// oomKills describes the latest OOM kills the guest console log in stateDir
// records since since, at most failureCauseLines of them.
func oomKills(stateDir string, since time.Time) []string {
	console, _ := readLogsTail(vm.ConsoleLogPaths(stateDir), oomConsoleTail)
	since = since.Add(-oomClockSlack)
	var kills []string
	for line := range strings.SplitSeq(console, "\n") {
		m := oomKillLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, m[1]); err != nil || at.Before(since) {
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
// killed by a signal it waits up to oomLogWait for the guest's report.
func sessionOOMKills(stateDir string, since time.Time, signaled bool) []string {
	deadline := time.Now().Add(oomLogWait)
	for {
		kills := oomKills(stateDir, since)
		if len(kills) > 0 || !signaled || time.Now().After(deadline) {
			return kills
		}
		time.Sleep(oomLogPoll)
	}
}

// oomNote explains the OOM kills of a session in an error message.
func oomNote(ws string, kills []string) string {
	return fmt.Sprintf("the VM ran out of memory and the kernel killed %s; raise memory of workspace %q or run fewer memory-hungry jobs at once", strings.Join(kills, ", "), ws)
}
