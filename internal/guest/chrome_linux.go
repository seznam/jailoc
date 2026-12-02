package guest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/stacklok/go-microvm/guest/reaper"
)

const (
	// chromeNSSDir is the NSS database Chrome on Linux reads user-added
	// roots from, below the agent's home.
	chromeNSSDir = ".pki/nssdb"
	// chromeBackoffMin and chromeBackoffMax bound the wait before Chrome is
	// restarted; the wait doubles while Chrome keeps exiting soon after it
	// starts.
	chromeBackoffMin = time.Second
	chromeBackoffMax = 30 * time.Second
	// chromeStableAfter is how long Chrome must run for the next restart to
	// wait chromeBackoffMin again.
	chromeStableAfter = time.Minute
	// chromePollEvery is how often the supervisor checks that Chrome runs.
	chromePollEvery = 500 * time.Millisecond
	// chromeHelperTimeout bounds each mkdir and certutil run of a CA sync.
	chromeHelperTimeout = 30 * time.Second
)

// chromeSpec is Chrome on the desktop with remote debugging on loopback. It
// runs ChromeBinary directly, not the wrapper of the Chrome layer, so an
// explicit image only needs the package. The sandbox stays on.
func chromeSpec(home string) desktopSpec {
	cdp := chromeCDPURL()
	return desktopSpec{
		name: "chrome",
		argv: []string{
			ChromeBinary,
			"--user-data-dir=" + filepath.Join(home, ChromeProfileDir),
			"--remote-debugging-port=" + strconv.Itoa(ChromeCDPPort),
			"--remote-debugging-address=" + desktopHost,
			"--no-first-run", "--no-default-browser-check",
			"--password-store=basic",
		},
		ready: func() error { return httpReady(cdp+"/json/version", "application/json") },
	}
}

// chromeCDPURL is the CDP endpoint of the desktop Chrome inside the VM.
func chromeCDPURL() string {
	return "http://" + net.JoinHostPort(desktopHost, strconv.Itoa(ChromeCDPPort))
}

// chromeBackoff returns the wait before Chrome is started again after it ran
// for ran, given the previous wait prev (0 before the first restart). Chrome
// that ran for chromeStableAfter or more waits chromeBackoffMin again.
func chromeBackoff(prev, ran time.Duration) time.Duration {
	if prev == 0 || ran >= chromeStableAfter {
		return chromeBackoffMin
	}
	return min(prev*2, chromeBackoffMax)
}

// chromeLoop is how the Chrome supervisor starts and watches Chrome; tests
// replace the process and the clock.
type chromeLoop struct {
	// start starts Chrome and returns its PID.
	start func() (int, error)
	// running reports whether the Chrome process pid still runs.
	running func(pid int) bool
	// reap ends what is left of the process group of the Chrome pid, whose
	// browser process exited: its helpers (zygote, renderers, crash
	// handler) would pile up with every restart.
	reap func(pid int)
	// ready reports nil once Chrome serves CDP.
	ready func() error
	now   func() time.Time
	// wait sleeps d and reports true, or returns false as soon as stop is
	// closed.
	wait func(stop <-chan struct{}, d time.Duration) bool
}

// run keeps Chrome running until stop is closed: it starts Chrome, watches
// it, and starts it again after chromeBackoff when it exits, whether the user
// closed its window or it crashed.
func (l chromeLoop) run(logger *slog.Logger, stop <-chan struct{}) {
	var backoff time.Duration
	for {
		began := l.now()
		pid, err := l.start()
		if err != nil {
			logger.Error("start desktop Chrome", "error", err)
		} else {
			logger.Info("desktop program started", "program", "chrome", "pid", pid)
			ready := false
			for l.running(pid) {
				if !ready && l.ready() == nil {
					ready = true
					logger.Info("desktop Chrome ready", "pid", pid, "cdp", chromeCDPURL())
				}
				if !l.wait(stop, chromePollEvery) {
					return
				}
			}
			logger.Warn("desktop Chrome exited", "pid", pid, "ran", l.now().Sub(began).Round(time.Second))
			l.reap(pid)
		}
		backoff = chromeBackoff(backoff, l.now().Sub(began))
		if !l.wait(stop, backoff) {
			return
		}
	}
}

// chromeSupervisor is the running Chrome supervisor of a desktop.
type chromeSupervisor struct {
	stopCh chan struct{}
	done   chan struct{}
	mu     sync.Mutex
	// proc is the Chrome started last; pid 0 before the first start.
	proc desktopProc
	// cas keeps Chrome's NSS database in line with the forwarded CA bundle.
	cas *chromeCAs
}

// startChrome starts the supervisor of spec, which brings Chrome's NSS
// database in line with the forwarded CA bundle, caBundle until a reload
// replaces it, before every start of Chrome.
func startChrome(logger *slog.Logger, spec desktopSpec, run desktopRun, acct account, caBundle string) *chromeSupervisor {
	s := &chromeSupervisor{
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		cas: newChromeCAs(logger, caBundle, func(ctx context.Context, bundle string) error {
			return syncChromeCAs(bundle, acct, run.env, agentRunner(ctx, chromeHelperTimeout))
		}),
	}
	loop := chromeLoop{
		start: func() (int, error) {
			s.cas.syncNow()
			pid, err := run.start(spec)
			if err != nil {
				return 0, err
			}
			s.mu.Lock()
			s.proc = desktopProc{name: spec.name, pid: pid, spec: spec}
			s.mu.Unlock()
			return pid, nil
		},
		running: leaderRunning,
		reap: func(pid int) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.proc.pid != pid {
				return
			}
			signalGroup(logger, s.proc, syscall.SIGKILL)
			// Its group is gone; halt has nothing left to stop.
			s.proc = desktopProc{}
		},
		ready: spec.ready,
		now:   time.Now,
		wait: func(stop <-chan struct{}, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-stop:
				return false
			case <-t.C:
				return true
			}
		},
	}
	go func() {
		defer close(s.done)
		loop.run(logger, s.stopCh)
	}()
	return s
}

// halt stops the supervisor, killing a CA sync still in progress, and
// returns the Chrome it started last, whose process group is still to be
// stopped even when its browser process already exited, or nothing when
// none was started since the last reap.
func (s *chromeSupervisor) halt() []desktopProc {
	s.cas.stop()
	close(s.stopCh)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc.pid == 0 {
		return nil
	}
	return []desktopProc{s.proc}
}

// chromeCAs keeps Chrome's NSS database in line with the forwarded CA
// bundle: before every start of Chrome (syncNow) and, in the background, after
// a reload (setBundle), which must not wait for the helpers. Chrome reads the
// database when it starts, so an open Chrome may trust a new root only once
// it restarts.
type chromeCAs struct {
	ctx    context.Context
	cancel context.CancelFunc
	logger *slog.Logger
	// sync brings the database in line with a bundle; ctx ends its helpers.
	sync func(ctx context.Context, bundle string) error
	// kick asks the background loop for a sync; done closes when it ends.
	kick chan struct{}
	done chan struct{}
	// syncMu serializes syncs; mu guards bundle, the forwarded CA bundle of
	// the last boot or reload (Config.CABundle; empty without one).
	syncMu sync.Mutex
	mu     sync.Mutex
	bundle string
}

func newChromeCAs(logger *slog.Logger, bundle string, sync func(ctx context.Context, bundle string) error) *chromeCAs {
	ctx, cancel := context.WithCancel(context.Background())
	c := &chromeCAs{ctx: ctx, cancel: cancel, logger: logger, sync: sync, kick: make(chan struct{}, 1), done: make(chan struct{}), bundle: bundle}
	go func() {
		defer close(c.done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.kick:
				c.syncNow()
			}
		}
	}()
	return c
}

// setBundle records the bundle of a reload and has the background loop sync
// it; it does not wait. Reloads that come while a sync runs share one more
// sync, of the latest bundle.
func (c *chromeCAs) setBundle(bundle string) {
	c.mu.Lock()
	c.bundle = bundle
	c.mu.Unlock()
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// syncNow syncs the database with the latest bundle. A failure only costs
// Chrome the forwarded roots, so it is logged, unless stop ended it.
func (c *chromeCAs) syncNow() {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	c.mu.Lock()
	bundle := c.bundle
	c.mu.Unlock()
	if err := c.sync(c.ctx, bundle); err != nil && c.ctx.Err() == nil {
		c.logger.Warn("forwarded CA bundle not synced into Chrome", "error", err)
	}
}

// stop kills the helpers of a sync in progress and ends the background loop.
func (c *chromeCAs) stop() {
	c.cancel()
	<-c.done
}

// agentCommand runs a program as the agent user with env and the given
// standard input, and returns its standard output.
type agentCommand func(acct account, env []string, stdin []byte, name string, args ...string) ([]byte, error)

// agentRunner is the agentCommand of the guest. Each program is killed after
// timeout or once ctx is done: it runs as the agent user, who can stop it,
// and must not hold up a reload or the shutdown of the desktop.
func agentRunner(ctx context.Context, timeout time.Duration) agentCommand {
	return func(acct account, env []string, stdin []byte, name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // G204: fixed programs, arguments built by the guest
		cmd.Env = env
		cmd.Dir = acct.home
		cmd.Stdin = bytes.NewReader(stdin)
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: acct.uid, Gid: acct.gid}}
		out, err := runTracked(cmd)
		if err != nil && ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
		}
		return out, err
	}
}

// runTracked runs cmd and returns its standard output. The reaper must not
// collect its exit status before Wait. A cmd of exec.CommandContext is
// killed when its context ends.
func runTracked(cmd *exec.Cmd) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// Children of a killed program may keep its output open.
	cmd.WaitDelay = time.Second
	release, err := reaper.Track(cmd, cmd.Start)
	if err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Args[0], err)
	}
	err = cmd.Wait()
	release()
	if err != nil {
		return nil, fmt.Errorf("%s %v: %w: %s", cmd.Args[0], cmd.Args[1:], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}

// chromeCAName matches the nickname jailoc gives a forwarded CA in Chrome's
// NSS database at the start of a certutil -L line.
var chromeCAName = regexp.MustCompile(`(?m)^(jailoc CA [0-9a-f]{16})\s`)

// syncChromeCAs makes the jailoc CAs in the NSS database Chrome reads in
// the agent's home the certificates of the forwarded CA bundle at bundle
// (Config.CABundle; empty without one): it adds the missing ones and deletes
// the ones the bundle no longer has. Other certificates stay. It creates the
// database only when there is something to add. Every step runs as the
// agent user: the home is the agent's, so root must not follow paths in it.
func syncChromeCAs(bundle string, acct account, env []string, run agentCommand) error {
	type ca struct {
		name string
		pem  []byte
	}
	var want []ca
	if bundle != "" {
		pemBytes, err := os.ReadFile(bundle) //nolint:gosec // G304: the host-forwarded CA bundle path
		if err != nil {
			return fmt.Errorf("read the CA bundle: %w", err)
		}
		for rest := pemBytes; ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			if block.Type == "CERTIFICATE" {
				sum := sha256.Sum256(block.Bytes)
				want = append(want, ca{fmt.Sprintf("jailoc CA %x", sum[:8]), pem.EncodeToMemory(block)})
			}
		}
	}
	db := filepath.Join(acct.home, chromeNSSDir)
	if _, err := os.Stat(filepath.Join(db, "cert9.db")); err != nil {
		if len(want) == 0 {
			return nil
		}
		if _, err := run(acct, env, nil, "mkdir", "-p", "-m", "0700", db); err != nil {
			return fmt.Errorf("create the NSS database directory: %w", err)
		}
		if _, err := run(acct, env, nil, "certutil", "-N", "--empty-password", "-d", "sql:"+db); err != nil {
			return fmt.Errorf("create the NSS database: %w", err)
		}
	}
	listing, err := run(acct, env, nil, "certutil", "-L", "-d", "sql:"+db)
	if err != nil {
		return fmt.Errorf("list the NSS database: %w", err)
	}
	have := map[string]bool{}
	for _, m := range chromeCAName.FindAllSubmatch(listing, -1) {
		have[string(m[1])] = true
	}
	keep := map[string]bool{}
	for _, c := range want {
		keep[c.name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(have)) {
		if keep[name] {
			continue
		}
		if _, err := run(acct, env, nil, "certutil", "-D", "-d", "sql:"+db, "-n", name); err != nil {
			return fmt.Errorf("delete %s: %w", name, err)
		}
	}
	for _, c := range want {
		if have[c.name] {
			continue
		}
		have[c.name] = true // a bundle may list a certificate twice
		if _, err := run(acct, env, c.pem, "certutil", "-A", "-d", "sql:"+db, "-n", c.name, "-t", "C,,", "-a"); err != nil {
			return fmt.Errorf("add %s: %w", c.name, err)
		}
	}
	return nil
}
