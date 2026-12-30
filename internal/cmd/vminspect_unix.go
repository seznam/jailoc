//go:build darwin || linux

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/guest/session"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"
)

func trafficVM(ctx context.Context, ws *workspace.Resolved, v logView, all bool, w io.Writer) error {
	f := newTrafficFormatter(all)
	path := vm.TrafficLog(vmStateDir(ws.Name))
	return tailLog(ctx, w, []logFile{{path: path + ".1"}, {path: path}}, v, f.line)
}

func execLogVM(ctx context.Context, ws *workspace.Resolved, v logView, all bool, w io.Writer) error {
	root := vm.GuestDataDir(vmStateDir(ws.Name))
	f := newExecFormatter(all)
	return tailLog(ctx, w, []logFile{{root: root, path: vm.ExecLogName + ".1"}, {root: root, path: vm.ExecLogName}}, v, f.line)
}

// dialRunningVM checks that the workspace VM runs the current guest,
// delivers its secrets and connects to it over SSH.
func dialRunningVM(ctx context.Context, ws *workspace.Resolved) (*ssh.Client, error) {
	st, err := runningVM(vmStateDir(ws.Name))
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("workspace %q is not running; start it with jailoc up", ws.Name)
	}
	if err := checkGuestCurrent(ws.Name); err != nil {
		return nil, err
	}
	if err := ensureSecrets(ctx, ws); err != nil {
		return nil, err
	}
	return vm.DialSSH(ctx, vmStateDir(ws.Name))
}

// execVM runs args (a login shell when empty) as the agent user in the
// running workspace VM, attached to the local terminal.
func execVM(cmd *cobra.Command, ws *workspace.Resolved, args []string) error {
	client, err := dialRunningVM(cmd.Context(), ws)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open ssh session: %w", err)
	}
	defer func() { _ = sess.Close() }()

	if len(args) == 0 {
		args = []string{"/bin/sh", "-c", `exec "${SHELL:-/bin/sh}" -l`}
	}
	cmdline := guestExecCommand(execDir(ws), execEnv(), args, false)

	fd := int(os.Stdin.Fd()) //nolint:gosec // G115: file descriptors fit in int
	sess.Stdin, sess.Stdout, sess.Stderr = os.Stdin, os.Stdout, os.Stderr
	if term.IsTerminal(fd) {
		w, h, err := term.GetSize(fd)
		if err != nil {
			w, h = 80, 24
		}
		termName := os.Getenv("TERM")
		if termName == "" {
			termName = "xterm-256color"
		}
		if err := sess.RequestPty(termName, h, w, ssh.TerminalModes{ssh.ECHO: 1}); err != nil {
			return fmt.Errorf("request terminal: %w", err)
		}
		status := newStartupStatus(os.Stdout, nil)
		outTTY := term.IsTerminal(int(os.Stdout.Fd())) //nolint:gosec // G115: file descriptors fit in int
		if outTTY {
			sess.Stdout = status
		}
		old, err := term.MakeRaw(fd)
		if err == nil {
			defer func() {
				if outTTY {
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
					_ = sess.WindowChange(h, w)
				}
			}
		}()
	}
	if term.IsTerminal(fd) {
		err = sess.Run(shellJoin(cmdline))
	} else {
		err = runSessionUntilCancelled(cmd.Context(), sess, shellJoin(cmdline))
	}
	var exitErr *ssh.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exitErr):
		cmd.SilenceErrors = true
		return exitStatusError{code: exitErr.ExitStatus()}
	case errors.Is(err, io.EOF) || strings.Contains(err.Error(), "remote command exited without exit status"):
		return fmt.Errorf("connection to workspace %q lost", ws.Name)
	default:
		return fmt.Errorf("run in workspace %q: %w", ws.Name, err)
	}
}

// execDetachedVM starts args as the agent user in a new detachable session
// in the running workspace VM and prints the session ID without attaching.
func execDetachedVM(cmd *cobra.Command, ws *workspace.Resolved, args []string) error {
	client, err := dialRunningVM(cmd.Context(), ws)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	sess, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("open ssh session: %w", err)
	}
	defer func() { _ = sess.Close() }()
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
	if err := sess.Start(shellJoin(guestExecCommand(execDir(ws), execEnv(), args, true))); err != nil {
		return fmt.Errorf("start session in workspace %q: %w", ws.Name, err)
	}
	id, err := readSessionID(stdout)
	// The guest command attaches to the new session until its input closes;
	// the session keeps running without a client.
	_ = stdin.Close()
	_, _ = io.Copy(io.Discard, stdout)
	// The guest writes the ID before it attaches, so a failure after the ID
	// still shows in its exit status.
	if waitErr := sess.Wait(); err == nil {
		err = waitErr
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("start session in workspace %q: %s", ws.Name, escapeLines(strings.TrimPrefix(msg, "jailoc-guest: ")))
		}
		return fmt.Errorf("start session in workspace %q: %w", ws.Name, err)
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), id)
	return err
}

// readSessionID reads the ID of the session from the first frame the
// guest's session open command writes.
func readSessionID(r io.Reader) (string, error) {
	f, err := session.ReadFrame(r)
	if err != nil {
		return "", fmt.Errorf("read session ID: %w", err)
	}
	if f.Type != session.FrameInfo || len(f.Payload) == 0 {
		return "", fmt.Errorf("read session ID: unexpected frame %q", f.Type)
	}
	return string(f.Payload), nil
}

// execEnv is the terminal environment of commands run with jailoc exec.
func execEnv() []string {
	env := terminalEnv()
	if os.Getenv("TERM") == "" {
		env = append(env, "TERM=xterm-256color")
	}
	return env
}

// guestExecCommand returns the jailoc-guest command line that runs args in
// dir with env added to the session environment: in a new detachable
// session when detach is set, else directly.
func guestExecCommand(dir string, env, args []string, detach bool) []string {
	cmdline := []string{guest.BinaryPath, "run", "-C", dir}
	if detach {
		cmdline = []string{guest.BinaryPath, "session", "open", "--new", "--exec", "-C", dir}
	}
	for _, kv := range env {
		cmdline = append(cmdline, "-e", kv)
	}
	return append(append(cmdline, "--"), args...)
}

// execDir is the current directory when the workspace shares it, else the
// first workspace path.
func execDir(ws *workspace.Resolved) string {
	cwd, err := os.Getwd()
	if err == nil {
		for _, p := range ws.Paths {
			if rel, err := filepath.Rel(p, cwd); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
				return cwd
			}
		}
	}
	if len(ws.Paths) > 0 {
		return ws.Paths[0]
	}
	return "/home/agent"
}

// execCancelGrace is how long a cancelled non-terminal exec waits for the
// guest command to exit after it is sent SIGTERM.
const execCancelGrace = 2 * time.Second

// runSessionUntilCancelled runs cmdline and returns when it exits. When ctx is
// cancelled first, for example by SIGINT or SIGTERM, it asks the guest to stop
// the command with SIGTERM, closes the session if the command is still running
// after execCancelGrace, and returns an error with exit status 143.
func runSessionUntilCancelled(ctx context.Context, sess *ssh.Session, cmdline string) error {
	if err := sess.Start(cmdline); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}

	_ = sess.Signal(ssh.SIGTERM)
	timer := time.NewTimer(execCancelGrace)
	defer timer.Stop()
	select {
	case err := <-done:
		_ = err // the command was cancelled; report 143 regardless of its status
	case <-timer.C:
		_ = sess.Close()
		if err := <-done; err != nil {
			_ = err
		}
	}

	return exitStatusError{code: 128 + int(syscall.SIGTERM)}
}
