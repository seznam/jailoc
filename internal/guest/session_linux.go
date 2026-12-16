//go:build linux

package guest

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/guest/session"
)

// SessionsDir holds the sockets and metadata of detachable sessions.
const SessionsDir = "/run/jailoc/sessions"

// Session runs the "session" subcommand of jailoc-guest:
//
//	session open [--new] [--id ID] [--agent NAME] [--rows N --cols N] [-C DIR] [-e K=V]... -- CMD...
//	session list
//	session stop ID
//	session serve ID
//
// open attaches stdin and stdout, which carry the session frame protocol,
// to the session started in DIR (or ID), creating one when none runs. When
// it creates one, it reports what the harness NAME installs before it
// starts.
func Session(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("session: missing subcommand")
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("session: locate jailoc-guest: %w", err)
	}
	switch args[0] {
	case "serve":
		if len(args) != 2 {
			return errors.New("session serve: want ID")
		}
		return session.Serve(SessionsDir, args[1])
	case "stop":
		if len(args) != 2 {
			return errors.New("session stop: want ID")
		}
		return session.Stop(SessionsDir, args[1])
	case "list":
		infos, err := session.List(SessionsDir)
		if err != nil {
			return err
		}
		for i := range infos {
			infos[i].Argv, infos[i].Env = nil, nil
		}
		if infos == nil {
			infos = []session.Info{}
		}
		return json.NewEncoder(stdout).Encode(infos)
	case "open":
		return openSession(self, args[1:], stdin, stdout)
	default:
		return fmt.Errorf("session: unknown subcommand %q", args[0])
	}
}

func openSession(self string, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("session open", flag.ContinueOnError)
	newSession := fs.Bool("new", false, "always start a new session")
	id := fs.String("id", "", "attach to this session")
	agentName := fs.String("agent", "", "harness of the command")
	execSession := fs.Bool("exec", false, "session of jailoc exec --detach, never reused for the directory (with -new)")
	dir := fs.String("C", "", "working directory")
	rows := fs.Uint("rows", 24, "initial rows")
	cols := fs.Uint("cols", 80, "initial columns")
	var env multiFlag
	fs.Var(&env, "e", "KEY=VALUE added to the program environment")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cmd := fs.Args()
	// The session of jailoc exec --detach runs the command through Exec,
	// whose failure would end the session only after its ID is reported.
	if *execSession && len(cmd) > 0 {
		if err := lookCommand(*dir, cmd[0]); err != nil {
			return err
		}
	}
	if *id == "" {
		var argv []string
		if len(cmd) > 0 {
			argv = []string{self, "run", "-C", *dir}
			for _, kv := range env {
				argv = append(argv, "-e", kv)
			}
			argv = append(append(argv, "--"), cmd...)
		}
		opts := session.Options{
			Name: strings.Join(cmd, " "), Dir: *dir, Argv: argv, Env: os.Environ(), Exec: *execSession,
			Rows: uint16(min(*rows, 0xffff)), Cols: uint16(min(*cols, 0xffff)), //nolint:gosec // G115: clamped
		}
		// Before the agent starts, which may install them. Only for a new
		// session: reattaching must not wait on the agent's configuration.
		var started []byte
		if *newSession || !sessionRuns(*dir) {
			started = startedPayload(*agentName, env, *dir)
		}
		holder := []string{self, "session", "serve"}
		var err error
		created := true
		if *newSession {
			*id, err = session.Create(SessionsDir, opts, holder)
		} else {
			*id, created, err = session.Open(SessionsDir, opts, holder)
		}
		if err != nil {
			return err
		}
		if err := session.WriteFrame(stdout, session.Frame{Type: session.FrameInfo, Payload: []byte(*id)}); err != nil {
			return err
		}
		if created {
			if err := session.WriteFrame(stdout, session.Frame{Type: session.FrameStarted, Payload: started}); err != nil {
				return err
			}
		}
		return session.Attach(SessionsDir, *id, stdin, stdout)
	}
	if err := session.WriteFrame(stdout, session.Frame{Type: session.FrameInfo, Payload: []byte(*id)}); err != nil {
		return err
	}
	return session.Attach(SessionsDir, *id, stdin, stdout)
}

// startedPayload returns the payload of FrameStarted for a session of the
// harness name: what it installs before it starts, or nothing.
func startedPayload(name string, extraEnv []string, dir string) []byte {
	h, ok := agent.Lookup(name)
	if !ok || h.Installs == nil {
		return nil
	}
	installs := h.Installs(programEnv(extraEnv), dir)
	if len(installs) == 0 {
		return nil
	}
	b, err := json.Marshal(session.Started{Install: installs})
	if err != nil || len(b) > maxStartedPayload {
		return nil
	}
	return b
}

// sessionRuns reports whether a session started in dir runs, which
// [session.Open] then attaches to.
func sessionRuns(dir string) bool {
	info, err := session.Find(SessionsDir, dir)
	return err == nil && info != nil
}

// maxStartedPayload bounds the FrameStarted payload: a hint is not worth
// failing the session over.
const maxStartedPayload = 16 << 10

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
