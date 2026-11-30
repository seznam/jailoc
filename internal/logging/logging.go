package logging

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

const maxLogSize = 5 * 1024 * 1024 // 5MB

// logFile tracks the current log file so repeated Init() calls do not leak FDs.
var logFile *os.File

// LevelTrace is the level below slog.LevelDebug that -vvv enables on the
// terminal. Log it with slog.Log(ctx, logging.LevelTrace, ...). It is never
// written to the log file.
const LevelTrace = slog.LevelDebug - 4

// base is the handler Init installed, which Tee keeps writing to.
var base slog.Handler

// term is the terminal stream's writer, gated so MuteTerminal can pause it.
var term gatedWriter

// gatedWriter serializes writes to the terminal and lets MuteTerminal pause
// them. mu is held for the whole of a write, so a mute that has returned
// guarantees no terminal write is in flight and none starts until it is lifted.
type gatedWriter struct {
	mu    sync.Mutex
	w     io.Writer
	muted int
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.muted > 0 {
		return len(p), nil
	}
	return g.w.Write(p)
}

// Init sets up the default slog logger: DEBUG and above to
// ~/.cache/jailoc/jailoc.log and, when verbosity > 0, also to w (1 Info and
// above, 2 Debug, 3 or more LevelTrace). If the log file is unavailable the
// terminal stream still works; with neither, records are discarded.
// Call it once at startup, before Tee. Never errors, never panics, never
// writes to stderr/stdout on its own.
func Init(w io.Writer, verbosity int) error {
	handlers := make([]slog.Handler, 0, 2)
	if f := openLogFile(); f != nil {
		handlers = append(handlers, slog.NewTextHandler(f, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	if verbosity > 0 && w != nil {
		term.mu.Lock()
		term.w = w
		term.mu.Unlock()
		handlers = append(handlers, slog.NewTextHandler(&term, &slog.HandlerOptions{
			Level:       terminalLevel(verbosity),
			ReplaceAttr: traceLabel,
		}))
	}

	switch len(handlers) {
	case 0:
		base = slog.NewTextHandler(io.Discard, nil)
	case 1:
		base = handlers[0]
	default:
		base = slog.NewMultiHandler(handlers...)
	}
	slog.SetDefault(slog.New(base))
	return nil
}

func terminalLevel(verbosity int) slog.Level {
	switch {
	case verbosity >= 3:
		return LevelTrace
	case verbosity == 2:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

// traceLabel renders LevelTrace as TRACE instead of DEBUG-4.
func traceLabel(_ []string, a slog.Attr) slog.Attr {
	if l, ok := a.Value.Any().(slog.Level); ok && a.Key == slog.LevelKey && l == LevelTrace {
		a.Value = slog.StringValue("TRACE")
	}
	return a
}

// openLogFile rotates and opens the log file, or returns nil if it cannot.
func openLogFile() *os.File {
	if logFile != nil {
		_ = logFile.Close()
		logFile = nil
	}

	logPath := logFilePath()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
		return nil
	}

	// Rotate if over size cap. If rename fails, truncate to enforce the limit.
	if info, err := os.Stat(logPath); err == nil && info.Size() > maxLogSize {
		if err := os.Rename(logPath, logPath+".1"); err != nil {
			_ = os.Truncate(logPath, 0)
		}
	}

	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640) //nolint:gosec // G304: path derived from os.UserHomeDir(), not user input
	if err != nil {
		return nil
	}
	logFile = f
	return f
}

// MuteTerminal pauses the terminal stream Init set up, for example while an
// interactive session owns the terminal, until the returned function is
// called. The log file and any Tee keep logging. When it returns, no terminal
// write is in flight. Mutes nest.
func MuteTerminal() (restore func()) {
	term.mu.Lock()
	term.muted++
	term.mu.Unlock()
	return func() {
		term.mu.Lock()
		term.muted--
		term.mu.Unlock()
	}
}

// Tee makes the default logger also write the records at Info level and
// above to w, until the returned function restores the logger before it.
func Tee(w io.Writer) (restore func()) {
	prev := slog.Default()
	h := slog.Handler(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
	// Without Init the default logger forwards to the log package, which
	// would forward back to the new default logger.
	if base != nil {
		h = slog.NewMultiHandler(base, h)
	}
	slog.SetDefault(slog.New(h))
	return func() { slog.SetDefault(prev) }
}

func logFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "jailoc", "jailoc.log")
	}
	return filepath.Join(home, ".cache", "jailoc", "jailoc.log")
}
