package logging

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func cleanupLogFile(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if logFile != nil {
			_ = logFile.Close()
			logFile = nil
		}
	})
}

func TestInitCreatesFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cleanupLogFile(t)

	if err := Init(nil, 0); err != nil {
		t.Fatalf("Init() error = %v, want nil", err)
	}

	info, err := os.Stat(logFilePath())
	if err != nil {
		t.Fatalf("os.Stat(%q) error = %v", logFilePath(), err)
	}

	if got, want := info.Mode().Perm(), os.FileMode(0o640); got != want {
		t.Fatalf("log file permissions = %v, want %v", got, want)
	}
}

func TestInitRotatesLargeFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cleanupLogFile(t)

	logPath := logFilePath()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
		t.Fatalf("os.MkdirAll(%q) error = %v", filepath.Dir(logPath), err)
	}

	if err := os.WriteFile(logPath, bytesOfSize(maxLogSize+1), 0o640); err != nil { //nolint:gosec // G306: 0o640 is intentional log file permission (owner rw, group r)
		t.Fatalf("os.WriteFile(%q) error = %v", logPath, err)
	}

	if err := Init(nil, 0); err != nil {
		t.Fatalf("Init() error = %v, want nil", err)
	}

	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Fatalf("rotated backup missing: %v", err)
	}

	info, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("os.Stat(%q) error = %v", logPath, err)
	}

	if info.Size() >= maxLogSize {
		t.Fatalf("rotated log size = %d, want < %d", info.Size(), maxLogSize)
	}
}

func TestInitGracefulDegradation(t *testing.T) {
	t.Setenv("HOME", "/dev/null")
	cleanupLogFile(t)

	if err := Init(nil, 0); err != nil {
		t.Fatalf("Init() error = %v, want nil", err)
	}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("slog.Debug panicked: %v", r)
		}
	}()

	slog.Debug("test")
}

func TestInitConcurrentWrites(t *testing.T) {
	home := t.TempDir()
	prevHome, hadHome := os.LookupEnv("HOME")
	if err := os.Setenv("HOME", home); err != nil {
		t.Fatalf("os.Setenv(HOME) error = %v", err)
	}
	t.Cleanup(func() {
		if hadHome {
			_ = os.Setenv("HOME", prevHome)
			return
		}
		_ = os.Unsetenv("HOME")
	})
	cleanupLogFile(t)

	if err := Init(nil, 0); err != nil {
		t.Fatalf("Init() error = %v, want nil", err)
	}

	var wg sync.WaitGroup
	wg.Add(10)
	for i := range 10 {
		go func(i int) {
			defer wg.Done()
			slog.Debug("msg", "i", i)
		}(i)
	}
	wg.Wait()
}

func bytesOfSize(size int) []byte {
	if size <= 0 {
		return []byte{}
	}

	buf := make([]byte, size)
	for i := range buf {
		buf[i] = 'x'
	}
	return buf
}

func TestTee(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cleanupLogFile(t)
	if err := Init(nil, 0); err != nil {
		t.Fatalf("Init() error = %v, want nil", err)
	}
	before := slog.Default()

	var tee bytes.Buffer
	restore := Tee(&tee)
	slog.Debug("debug only in the log file")
	slog.Info("step finished", "step", "build")
	restore()
	slog.Info("after restore")

	if slog.Default() != before {
		t.Error("restore did not bring back the previous logger")
	}
	got := tee.String()
	if !strings.Contains(got, `msg="step finished" step=build`) {
		t.Errorf("tee = %q, want the info record", got)
	}
	if strings.Contains(got, "debug only") || strings.Contains(got, "after restore") {
		t.Errorf("tee = %q, want neither debug records nor records after restore", got)
	}
	data, err := os.ReadFile(logFilePath())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"debug only in the log file", "step finished", "after restore"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("log file lacks %q", want)
		}
	}
}

// initLogging points HOME at a temp dir, runs Init with a terminal writer and
// restores the default logger when the test ends.
func initLogging(t *testing.T, home string, term io.Writer, verbosity int) {
	t.Helper()
	t.Setenv("HOME", home)
	cleanupLogFile(t)
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	if err := Init(term, verbosity); err != nil {
		t.Fatalf("Init() error = %v, want nil", err)
	}
}

func readLogFile(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(logFilePath())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInitVerbosityLevels(t *testing.T) {
	tests := []struct {
		name      string
		verbosity int
		present   []string
		absent    []string
	}{
		{"negative is silent", -1, nil, []string{"trace-msg", "debug-msg", "info-msg", "warn-msg"}},
		{"0 is silent", 0, nil, []string{"trace-msg", "debug-msg", "info-msg", "warn-msg"}},
		{"1 is info", 1, []string{"info-msg", "warn-msg"}, []string{"trace-msg", "debug-msg"}},
		{"2 is debug", 2, []string{"debug-msg", "info-msg", "warn-msg"}, []string{"trace-msg"}},
		{"3 is trace", 3, []string{"level=TRACE msg=trace-msg", "debug-msg", "info-msg", "warn-msg"}, []string{"DEBUG-4"}},
		{"above 3 is capped at trace", 7, []string{"level=TRACE msg=trace-msg", "debug-msg", "info-msg", "warn-msg"}, []string{"DEBUG-4"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var term bytes.Buffer
			initLogging(t, t.TempDir(), &term, tt.verbosity)
			slog.Log(context.Background(), LevelTrace, "trace-msg")
			slog.Debug("debug-msg")
			slog.Info("info-msg")
			slog.Warn("warn-msg")

			got := term.String()
			for _, want := range tt.present {
				if !strings.Contains(got, want) {
					t.Errorf("terminal = %q, want it to contain %q", got, want)
				}
			}
			for _, bad := range tt.absent {
				if strings.Contains(got, bad) {
					t.Errorf("terminal = %q, want it not to contain %q", got, bad)
				}
			}

			file := readLogFile(t)
			for _, want := range []string{"debug-msg", "info-msg", "warn-msg"} {
				if strings.Count(file, want) != 1 {
					t.Errorf("log file = %q, want %q exactly once", file, want)
				}
			}
			if strings.Contains(file, "trace-msg") {
				t.Errorf("log file = %q, want no trace records", file)
			}
		})
	}
}

func TestInitTerminalWithoutLogFile(t *testing.T) {
	var term, tee bytes.Buffer
	initLogging(t, "/dev/null", &term, 2)
	restore := Tee(&tee)
	defer restore()
	slog.Debug("debug-msg")
	slog.Info("info-msg")

	if got := term.String(); !strings.Contains(got, "debug-msg") || strings.Count(got, "info-msg") != 1 {
		t.Errorf("terminal = %q, want debug-msg and info-msg once", got)
	}
	if got := tee.String(); strings.Contains(got, "debug-msg") || strings.Count(got, "info-msg") != 1 {
		t.Errorf("tee = %q, want only info-msg once", got)
	}
}

func TestMuteTerminal(t *testing.T) {
	var term, tee bytes.Buffer
	initLogging(t, t.TempDir(), &term, 2)
	restoreTee := Tee(&tee)
	defer restoreTee()

	restore := MuteTerminal()
	slog.Info("muted-info")
	slog.Debug("muted-debug")
	if got := term.String(); got != "" {
		t.Errorf("terminal while muted = %q, want empty", got)
	}
	if got := tee.String(); strings.Count(got, "muted-info") != 1 {
		t.Errorf("tee while muted = %q, want muted-info once", got)
	}
	file := readLogFile(t)
	if !strings.Contains(file, "muted-info") || !strings.Contains(file, "muted-debug") {
		t.Errorf("log file while muted = %q, want both records", file)
	}

	restore()
	slog.Info("resumed")
	if got := term.String(); strings.Count(got, "resumed") != 1 || strings.Contains(got, "muted-") {
		t.Errorf("terminal after restore = %q, want only resumed", got)
	}
}

func TestMuteTerminalNested(t *testing.T) {
	var term bytes.Buffer
	initLogging(t, t.TempDir(), &term, 1)

	outer := MuteTerminal()
	inner := MuteTerminal()
	inner()
	slog.Info("still muted")
	outer()
	slog.Info("unmuted")

	if got := term.String(); strings.Contains(got, "still muted") || strings.Count(got, "unmuted") != 1 {
		t.Errorf("terminal = %q, want only unmuted", got)
	}
}
