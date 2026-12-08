//go:build darwin || linux

package cmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/fatih/color"
	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/guest/session"
	"github.com/seznam/jailoc/internal/logging"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

// detachMatcher finds the detach key sequence in terminal input that may
// arrive split across reads. Keys that start the sequence are held back
// until the next key decides. As in tmux, typing the first key twice sends
// it once to the agent.
//
// Agents may switch the terminal to an extended keyboard mode (xterm
// modifyOtherKeys, kitty keyboard protocol), in which Ctrl-b arrives as an
// escape sequence instead of byte 0x02, so input is split into keys and each
// key is decoded before it is compared. Key release and repeat events and
// presses of modifier keys alone do not break a sequence.
type detachMatcher struct {
	keys []byte
	idx  int    // keys matched so far
	held []byte // input since the first matched key
}

func newDetachMatcher(keys []byte) *detachMatcher {
	return &detachMatcher{keys: keys}
}

// feed returns the input to forward to the agent and whether the sequence
// was completed; input after a completed sequence is dropped. Matched keys
// are held across reads; a partial escape sequence is not, since terminals
// write each one at once and holding it would delay the Esc key.
func (m *detachMatcher) feed(chunk []byte) (out []byte, detach bool) {
	for len(chunk) > 0 {
		n, complete := nextKey(chunk)
		tok := chunk[:n]
		chunk = chunk[n:]
		if !complete {
			out = append(append(out, m.held...), tok...)
			m.idx, m.held = 0, nil
			break
		}
		if out, detach = m.settle(out, tok); detach {
			return out, true
		}
	}
	return out, false
}

func (m *detachMatcher) settle(out, tok []byte) ([]byte, bool) {
	key, ok, ignore := decodeKey(tok)
	switch {
	case ignore && m.idx > 0:
		m.held = append(m.held, tok...)
		return out, false
	case ok && key == m.keys[m.idx]:
		m.held = append(m.held, tok...)
		if m.idx++; m.idx == len(m.keys) {
			m.idx, m.held = 0, nil
			return out, true
		}
		return out, false
	case m.idx == 1 && ok && key == m.keys[0]:
		// The first key again: send it once, as tmux does.
		m.idx, m.held = 0, nil
		return append(out, tok...), false
	case m.idx > 0:
		// Not the sequence: send the held keys and try this one as its start.
		out = append(out, m.held...)
		m.idx, m.held = 0, nil
		return m.settle(out, tok)
	}
	return append(out, tok...), false
}

// nextKey returns the length of the first key in in: a CSI escape sequence,
// an SS3 sequence, Esc with the key typed with Alt, or a single byte.
// complete is false when in ends inside an escape sequence.
func nextKey(in []byte) (n int, complete bool) {
	if in[0] != 0x1b || len(in) == 1 {
		return 1, true
	}
	switch in[1] {
	case '[':
		for i := 2; i < len(in); i++ {
			switch b := in[i]; {
			case b >= 0x40 && b <= 0x7e:
				return i + 1, true
			case b < 0x20 || b > 0x7e:
				return i, true
			}
		}
		return len(in), false
	case 'O':
		if len(in) < 3 {
			return len(in), false
		}
		return 3, true
	}
	return 2, true
}

// Kitty keyboard protocol key codes of the modifier keys: shift, control,
// alt, super, hyper and meta (left and right), ISO level 3 and 5 shift.
const kittyModifierFirst, kittyModifierLast = 57441, 57454

// decodeKey returns the byte a key sends without extended keyboard modes.
// ignore reports a key release or repeat, or a press of a modifier key
// alone, which carry no input.
func decodeKey(tok []byte) (key byte, ok, ignore bool) {
	if len(tok) == 1 {
		return tok[0], true, false
	}
	if len(tok) < 3 || tok[1] != '[' || tok[2] < '0' || tok[2] > ';' {
		return 0, false, false
	}
	final := tok[len(tok)-1]
	var params [][]int
	for p := range bytes.SplitSeq(tok[2:len(tok)-1], []byte(";")) {
		var sub []int
		for s := range bytes.SplitSeq(p, []byte(":")) {
			v, err := strconv.Atoi(string(s))
			if err != nil {
				v = 0 // an empty field takes its default
			}
			sub = append(sub, v)
		}
		params = append(params, sub)
	}
	if len(params) >= 2 && len(params[1]) >= 2 && params[1][1] >= 2 {
		return 0, false, true // kitty release (3) or repeat (2) event
	}
	var code, shifted, mods int
	switch {
	case final == 'u':
		code = params[0][0]
		if len(params[0]) >= 2 {
			shifted = params[0][1]
		}
		if len(params) >= 2 {
			mods = params[1][0]
		}
		if code >= kittyModifierFirst && code <= kittyModifierLast {
			return 0, false, true
		}
	case final == '~' && len(params) == 3 && params[0][0] == 27:
		mods, code = params[1][0], params[2][0]
	default:
		return 0, false, false
	}
	// Modifiers are sent plus one; Caps Lock and Num Lock do not change keys.
	const shift, ctrl, locks = 1, 4, 64 | 128
	switch max(mods-1, 0) &^ locks {
	case 0:
		if code >= 0 && code < 0x80 {
			return byte(code), true, false
		}
	case shift:
		switch {
		case shifted > 0 && shifted < 0x80:
			return byte(shifted), true, false
		case code >= 'a' && code <= 'z':
			return byte(code - 0x20), true, false
		}
	case ctrl:
		switch {
		case code >= 'a' && code <= 'z':
			return byte(code - 0x60), true, false
		case code >= '@' && code <= '_':
			return byte(code - 0x40), true, false
		}
	}
	return 0, false, false
}

type sessionOutcome int

const (
	outcomeLost sessionOutcome = iota
	outcomeExited
	outcomeDetached
	outcomeKicked
)

// runSessionVM starts the workspace if needed and attaches the terminal to
// a detachable agent session in the VM: the one started in the same
// directory, or a new one. Closing the terminal or typing the detach keys
// detaches and leaves the agent running.
func runSessionVM(ctx context.Context, cfg *config.Config, ws *workspace.Resolved, opts vmSessionOptions) error {
	start := time.Now()
	consoleStart := consoleSnapshot(vmStateDir(ws.Name))
	if st, err := runningVM(vmStateDir(ws.Name)); err != nil {
		return err
	} else if st == nil {
		workspaceExplicit = true
		if err := runUpVM(ctx, cfg, ws); err != nil {
			return err
		}
	} else if err := checkGuestCurrent(ws.Name); err != nil {
		return err
	} else if err := checkAgentCurrent(ws); err != nil {
		return err
	} else if err := ensureSecrets(ctx, ws); err != nil {
		return err
	}
	if opts.attach != "" {
		// The guest attaches by ID; the hints after the session ends point
		// to the directory the session started in.
		dir, err := attachedSessionDir(ctx, ws, opts.attach, opts.dir)
		if err != nil {
			return err
		}
		opts.dir = dir
	}
	client, err := vm.DialSSH(ctx, vmStateDir(ws.Name))
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	if opts.attach == "" {
		if err := checkAgentBinary(client, ws); err != nil {
			return err
		}
	}
	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open ssh session: %w", err)
	}
	defer func() { _ = sess.Close() }()

	fd := int(os.Stdin.Fd()) //nolint:gosec // G115: file descriptors fit in int
	interactive := term.IsTerminal(fd)
	rows, cols := 24, 80
	if interactive {
		if w, h, err := term.GetSize(fd); err == nil {
			rows, cols = h, w
		}
	}

	cmdline := []string{guest.BinaryPath, "session", "open", "--rows", strconv.Itoa(rows), "--cols", strconv.Itoa(cols), "-C", opts.dir}
	if opts.attach != "" {
		cmdline = append(cmdline, "--id", opts.attach)
	} else if opts.newAgent || opts.session != "" || opts.cont {
		cmdline = append(cmdline, "--new")
	}
	if opts.attach == "" {
		cmdline = append(cmdline, "--agent", ws.Agent.Name)
	}
	env := terminalEnv()
	if os.Getenv("TERM") == "" {
		env = append(env, "TERM=xterm-256color")
	}
	for _, kv := range env {
		cmdline = append(cmdline, "-e", kv)
	}
	cmdline = append(append(cmdline, "--"), ws.Agent.Command(ws.AgentArgs, opts.session, opts.cont)...)

	stdin, err := sess.StdinPipe()
	if err != nil {
		return fmt.Errorf("open session input: %w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open session output: %w", err)
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	if err := sess.Start(shellJoin(cmdline)); err != nil {
		return fmt.Errorf("start session in workspace %q: %w", ws.Name, err)
	}
	logStep("open agent session", start, "workspace", ws.Name)

	starting := fmt.Sprintf("Starting %s in workspace %s…", ws.Agent.Title, ws.Name)
	notify := sessionNotifyFor(ws, interactive)
	id, outcome, code, diagnose := relaySession(fd, interactive, opts.detach, starting, ws.Agent.Title, notify, stdin, stdout, uint16(min(rows, 0xffff)), uint16(min(cols, 0xffff))) //nolint:gosec // G115: clamped
	// The guest command exits only after its input closes.
	_ = stdin.Close()
	_ = sess.Wait()

	switch outcome {
	case outcomeExited:
		if code != 0 {
			return agentExitError(ws, code, diagnose, vmStateDir(ws.Name), consoleStart, time.After(oomLogWait))
		}
		return nil
	case outcomeDetached:
		if opts.attach != "" {
			// Attached by ID, possibly to a jailoc exec --detach session,
			// which plain jailoc never picks.
			_, _ = color.New(color.FgCyan).Printf("Detached from session %s; it keeps running. Re-attach with `%s`.\n", id, jailocCommand(ws, "--attach", id, opts.dir))
			return nil
		}
		_, _ = color.New(color.FgCyan).Printf("Detached from session %s; the agent keeps running. Run jailoc in %s to re-attach.\n", id, opts.dir)
		return nil
	case outcomeKicked:
		_, _ = color.New(color.FgYellow).Printf("Session %s was attached from another terminal.\n", id)
		return nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("session in workspace %q: %s", ws.Name, msg)
	}
	err = lostSessionError(ws, id, opts.dir)
	if kills := oomKills(vmStateDir(ws.Name), consoleStart); len(kills) > 0 {
		return fmt.Errorf("%w; %s", err, oomNote(ws.Name, kills))
	}
	return err
}

// jailocCommand returns the jailoc command line that runs args in the
// workspace with the configuration file of this invocation.
func jailocCommand(ws *workspace.Resolved, args ...string) string {
	argv := []string{"jailoc"}
	if configFlag != "" {
		argv = append(argv, "--config", configFlag)
	}
	return shellQuote(append(append(argv, "-w", ws.Name), args...))
}

// lostSessionError reports a lost connection to session id, empty when the
// guest never reported one, and how to get back to the agent working in dir.
func lostSessionError(ws *workspace.Resolved, id, dir string) error {
	if id == "" {
		return fmt.Errorf("connection to workspace %q lost; the VM stopped or was stopped by `jailoc down`", ws.Name)
	}
	return fmt.Errorf("connection to workspace %q lost; if the VM still runs, session %s keeps running: re-attach with `%s`; if the VM restarted, continue the agent's last conversation with `%s`", ws.Name, id, jailocCommand(ws, "--attach", id, dir), jailocCommand(ws, "-c", dir))
}

// attachedSessionDir returns the directory session id started in, or reports
// that it does not run in the workspace VM, for example because the VM
// restarted since. dir is the directory jailoc runs for.
func attachedSessionDir(ctx context.Context, ws *workspace.Resolved, id, dir string) (string, error) {
	infos, err := vmSessions(ctx, ws)
	if err != nil {
		return "", err
	}
	if sessionDir, ok := runningSessionDir(infos, id); ok {
		return sessionDir, nil
	}
	return "", missingSessionError(ws, id, dir)
}

// runningSessionDir returns the directory of session id among the running
// sessions infos.
func runningSessionDir(infos []session.Info, id string) (string, bool) {
	for _, info := range infos {
		if info.ID == id {
			return info.Dir, true
		}
	}
	return "", false
}

// missingSessionError reports that session id does not run and how to get
// back to the agent working in dir.
func missingSessionError(ws *workspace.Resolved, id, dir string) error {
	return fmt.Errorf("session %s does not run in workspace %q; sessions end when the VM stops. List the running ones with `%s`, or continue the agent's last conversation with `%s`", escapeVisible(id), ws.Name, jailocCommand(ws, "sessions"), jailocCommand(ws, "-c", dir))
}

// agentExitError reports a failed agent exit with the OOM kills the console
// log in stateDir records since snapshot, read once settle fires: the
// guest's copy of the kernel report can reach the log after the exit status
// reaches jailoc.
func agentExitError(ws *workspace.Resolved, code int, diagnose bool, stateDir string, snapshot []os.FileInfo, settle <-chan time.Time) error {
	<-settle
	return formatAgentExitError(ws, code, diagnose, oomKills(stateDir, snapshot))
}

// formatAgentExitError reports the agent's exit status code, -1 when a
// signal killed it, with the OOM kills of the session (oomKills) as the
// likely cause or else, when diagnose is set, how to see why it failed.
func formatAgentExitError(ws *workspace.Resolved, code int, diagnose bool, oom []string) error {
	status := fmt.Sprintf("%s exited with status %d", ws.Agent.Binary, code)
	if code < 0 {
		status = ws.Agent.Binary + " was killed by a signal"
	}
	switch {
	case len(oom) > 0:
		return fmt.Errorf("%s; %s", status, oomNote(ws.Name, oom))
	case diagnose && len(ws.Agent.Diagnose) > 0:
		return fmt.Errorf("%s; run `%s` for details", status, jailocCommand(ws, append([]string{"exec", "--", ws.Agent.Binary}, ws.Agent.Diagnose...)...))
	}
	return errors.New(status)
}

// relaySession connects the local terminal to the session protocol on
// in/out until the session ends, the user detaches or another terminal
// takes the session over. In an interactive terminal it prints starting
// when the guest reports a newly started session, and keeps it, or the
// plugins the agent title installs, with a spinner and the time elapsed on
// the alternate screen until the agent draws, so the screen is not blank
// while the agent boots. notify selects the notifications sent while the
// terminal is unfocused.
func relaySession(fd int, interactive bool, detachKeys []byte, starting, title string, notify sessionNotify, in io.WriteCloser, out io.Reader, rows, cols uint16) (id string, outcome sessionOutcome, code int, diagnose bool) {
	var writeMu sync.Mutex
	send := func(f session.Frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return session.WriteFrame(in, f)
	}
	if err := send(session.SizeFrame(session.FrameHello, rows, cols)); err != nil {
		return "", outcomeLost, 0, false
	}

	status := newStartupStatus(os.Stdout, func() (cols, rows int) {
		if w, h, err := term.GetSize(fd); err == nil {
			return w, h
		}
		return 80, 24
	})
	defer status.stop()

	raw := false
	if interactive {
		// Registered first, so it runs after the terminal reset below: a
		// log line must not land in the agent's screen or the reset.
		defer logging.MuteTerminal()()
		old, err := term.MakeRaw(fd)
		if err == nil {
			raw = true
			defer func() {
				// Stop the startup animator before resetting terminal modes so
				// a ticker cannot draw on the main screen after leaving the
				// alternate screen.
				status.stop()
				// The agent cannot turn its terminal features off when the
				// session detaches or the VM dies, so reset them here.
				if term.IsTerminal(int(os.Stdout.Fd())) { //nolint:gosec // G115: file descriptors fit in int
					// End a notification the terminal took only part of, so
					// the resets below are not swallowed by it.
					status.settle()
					resetSessionTerminalModes(os.Stdout, status.altScreen())
				}
				_ = term.Restore(fd, old)
			}()
		}
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if w, h, err := term.GetSize(fd); err == nil {
					_ = send(session.SizeFrame(session.FrameResize, uint16(min(h, 0xffff)), uint16(min(w, 0xffff)))) //nolint:gosec // G115: clamped
				}
			}
		}()
	}

	var clipboard *osc52Bridge
	if interactive {
		clipQueue := newHostClipboardQueue(copyToHostClipboard)
		defer clipQueue.close()
		clipboard = newOSC52Bridge(clipQueue.enqueue, os.Getenv("TMUX") != "")
	}

	osc := &notifyOSCFilter{}
	var notes *notifier
	post := func(k notifyKind) {
		if notes != nil {
			notes.post(k, sessionLabel(osc.titles.title))
		}
	}
	var focusIn *focusInput
	var focusOut *focusOutput
	if raw && term.IsTerminal(int(os.Stdout.Fd())) { //nolint:gosec // G115: file descriptors fit in int
		notes, focusIn, focusOut = notify.start(status)
		if notes != nil {
			// Notifications name the session by the terminal title the agent sets.
			osc.titles = &titleOutput{}
		}
	}
	var tail []byte
	const maxTail = 512
	// forward passes agent output on to the terminal.
	forward := func(payload []byte) {
		if focusOut != nil {
			payload = focusOut.feed(payload)
		}
		if clipboard != nil {
			payload = clipboard.feed(payload)
		}
		tail = append(tail, payload...)
		if len(tail) > maxTail {
			tail = tail[len(tail)-maxTail:]
		}
		_ = status.write(payload)
	}
	// Whatever way the session ends, bytes held back as a possible start of
	// a notification belong to the agent's output: pass them on. Registered
	// after the clipboard queue and before the notifier's stop, so it runs
	// after the notifier ended and before the clipboard closes and the
	// terminal modes are reset. It stops the startup animation first, so a
	// tick cannot draw next to the unfinished sequence.
	defer func() {
		if held := osc.finish(); len(held) > 0 {
			status.stop()
			forward(held)
		}
	}()
	if notes != nil {
		// Registered after the clipboard queue, so it runs before its close
		// and before the terminal modes are reset. Notifications of an agent
		// that exited are still sent, briefly; a detached, taken over or lost
		// session sends none.
		defer func() {
			if outcome == outcomeExited {
				notes.drain(notifyDrain)
			} else {
				notes.stop()
			}
		}()
	}

	detached := make(chan struct{})
	matcher := newDetachMatcher(detachKeys)
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				chunk, detach := append([]byte(nil), buf[:n]...), false
				if focusIn != nil {
					chunk = focusIn.feed(chunk)
				}
				if interactive && len(detachKeys) > 0 {
					chunk, detach = matcher.feed(chunk)
				}
				if len(chunk) > 0 && send(session.Frame{Type: session.FrameData, Payload: chunk}) != nil {
					return
				}
				if detach {
					close(detached)
					_ = in.Close()
					return
				}
			}
			if err != nil {
				_ = in.Close()
				return
			}
		}
	}()

	var created bool
	for {
		f, err := session.ReadFrame(out)
		if err != nil {
			select {
			case <-detached:
				return id, outcomeDetached, 0, false
			default:
				return id, outcomeLost, 0, false
			}
		}
		switch f.Type {
		case session.FrameInfo:
			id = string(f.Payload)
		case session.FrameStarted:
			created = true
			if interactive {
				// The terminal is raw: return the carriage explicitly.
				_, _ = fmt.Fprintf(os.Stdout, "\x1b[2m%s\x1b[0m\r\n", starting)
				// The status draws escape sequences, so only into a terminal.
				if term.IsTerminal(int(os.Stdout.Fd())) { //nolint:gosec // G115: file descriptors fit in int
					status.start(startupMessage(starting, title, session.ParseStarted(f.Payload)))
					go status.animate()
				}
			}
		case session.FrameData:
			payload := f.Payload
			if notify.plugin {
				payload = osc.feed(payload, post)
			}
			forward(payload)
		case session.FrameExit:
			code, _ = session.ParseExit(f.Payload)
			diagnose = (created && !status.visible()) || bytes.Contains(tail, []byte("Check server logs for details."))
			return id, outcomeExited, code, diagnose
		case session.FrameKicked:
			return id, outcomeKicked, 0, false
		}
	}
}

// listSessionsVM prints the agent sessions running in the workspace VM.
func listSessionsVM(ctx context.Context, ws *workspace.Resolved) error {
	infos, err := vmSessions(ctx, ws)
	if err != nil {
		return err
	}
	if len(infos) == 0 {
		fmt.Printf("No agent sessions in workspace %s\n", ws.Name)
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSTATE\tSTARTED\tDIRECTORY\tCOMMAND")
	for _, info := range infos {
		state := "detached"
		if info.Attached {
			state = "attached"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", escapeVisible(info.ID), state, info.Created.Local().Format(time.DateTime), escapeVisible(info.Dir), escapeVisible(info.Name))
	}
	return tw.Flush()
}

// stopSessionVM ends an agent session in the workspace VM.
func stopSessionVM(ctx context.Context, ws *workspace.Resolved, id string) error {
	if _, err := vmCommand(ctx, ws, []string{guest.BinaryPath, "session", "stop", id}); err != nil {
		return err
	}
	_, _ = color.New(color.FgGreen).Printf("Stopped session %s\n", id)
	return nil
}

func vmSessions(ctx context.Context, ws *workspace.Resolved) ([]session.Info, error) {
	out, err := vmCommand(ctx, ws, []string{guest.BinaryPath, "session", "list"})
	if err != nil {
		return nil, err
	}
	var infos []session.Info
	if err := json.Unmarshal(out, &infos); err != nil {
		return nil, fmt.Errorf("parse sessions of workspace %q: %w", ws.Name, err)
	}
	return infos, nil
}

// vmCommand runs a command in the running workspace VM and returns its
// output.
func vmCommand(ctx context.Context, ws *workspace.Resolved, cmdline []string) ([]byte, error) {
	st, err := runningVM(vmStateDir(ws.Name))
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("workspace %q is not running", ws.Name)
	}
	client, err := vm.DialSSH(ctx, vmStateDir(ws.Name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	sess, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("open ssh session: %w", err)
	}
	defer func() { _ = sess.Close() }()
	var stdout, stderr bytes.Buffer
	sess.Stdout, sess.Stderr = &stdout, &stderr
	if err := sess.Run(shellJoin(cmdline)); err != nil {
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("%s", escapeLines(strings.TrimPrefix(strings.TrimSpace(stderr.String()), "jailoc-guest: ")))
		}
		return nil, fmt.Errorf("run in workspace %q: %w", ws.Name, err)
	}
	return stdout.Bytes(), nil
}

// checkGuestCurrent reports a running workspace VM whose jailoc-guest does
// not speak this jailoc's guest protocol, for example after an upgrade that
// changed it: the guest may not support the session commands jailoc runs.
// A guest of another jailoc version with the same protocol keeps working.
func checkGuestCurrent(name string) error {
	spec, err := vm.ReadSpec(vmStateDir(name))
	if err != nil || spec.GuestBinary == "" {
		return nil //nolint:nilerr // a missing spec is reported by the session itself
	}
	if guestCompatible(*spec) {
		return nil
	}
	return fmt.Errorf("workspace %q runs a jailoc-guest from a jailoc version with an incompatible guest protocol; run `jailoc restart %s` to update it (this ends its running sessions)", name, name)
}

// guestCompatible reports whether the jailoc-guest of the running VM speaks
// this jailoc's guest protocol. Guests of other jailoc versions that do keep
// working; their own changes apply at the next restart.
func guestCompatible(running vm.Spec) bool {
	return running.GuestProtocol == guest.Protocol
}

// guestIPv6 reports whether the running VM has guest IPv6. Guests and
// brokers before guest protocol 2 enable IPv6 regardless of the
// configuration, and their specs do not record it.
func guestIPv6(running vm.Spec) bool {
	return running.GuestProtocol < 2 || (running.Guest != nil && running.Guest.IPv6)
}

// checkAgentCurrent reports a running workspace VM that was started for
// another agent than the configured one: its image may lack the agent.
func checkAgentCurrent(ws *workspace.Resolved) error {
	spec, err := vm.ReadSpec(vmStateDir(ws.Name))
	if err != nil {
		return nil //nolint:nilerr // a missing spec is reported by the session itself
	}
	// Specs written before jailoc ran other agents than OpenCode name none.
	if running := cmp.Or(spec.Agent, agent.Default); running != ws.Agent.Name {
		return fmt.Errorf("workspace %q runs %s, but its configuration selects %s; run `jailoc restart %s` to switch (this ends its running sessions)", ws.Name, running, ws.Agent.Name, ws.Name)
	}
	return nil
}

// checkAgentBinary reports a workspace VM whose image lacks the agent, for
// example an image used as is or one built with install = false.
func checkAgentBinary(client *ssh.Client, ws *workspace.Resolved) error {
	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open ssh session: %w", err)
	}
	defer func() { _ = sess.Close() }()
	err = sess.Run(shellJoin([]string{guest.BinaryPath, "run", "--", "/bin/sh", "-c", `command -v "$0" >/dev/null`, ws.Agent.Binary}))
	var exitErr *ssh.ExitError
	switch {
	case errors.As(err, &exitErr):
		return fmt.Errorf("workspace %q: %s is not installed in the VM (no %s on PATH); install it in the workspace image, or let jailoc install it: it does so in the images it builds unless agents.%s install = false", ws.Name, ws.Agent.Title, ws.Agent.Binary, ws.Agent.Name)
	case err != nil:
		return fmt.Errorf("check agent in workspace %q: %w", ws.Name, err)
	}
	return nil
}
