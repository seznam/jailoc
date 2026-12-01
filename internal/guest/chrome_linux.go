package guest

import (
	"bytes"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	// chromeProfileDir is the Chrome profile below the agent's home. The
	// google-chrome wrapper of the Chrome layer names the same directory.
	chromeProfileDir = ".local/share/jailoc/chrome"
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
			"--user-data-dir=" + filepath.Join(home, chromeProfileDir),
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
}

// startChrome starts the supervisor of spec, which imports the forwarded CA
// bundle at caBundle before every start of Chrome.
func startChrome(logger *slog.Logger, spec desktopSpec, run desktopRun, acct account, caBundle string) *chromeSupervisor {
	s := &chromeSupervisor{stopCh: make(chan struct{}), done: make(chan struct{})}
	loop := chromeLoop{
		start: func() (int, error) {
			if err := importChromeCAs(caBundle, acct, run.env, runAsAgent); err != nil {
				logger.Warn("forwarded CA bundle not imported into Chrome", "error", err)
			}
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
		ready:   spec.ready,
		now:     time.Now,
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

// halt stops the supervisor and returns the Chrome it started last, still to
// be stopped, or nothing when none runs.
func (s *chromeSupervisor) halt() []desktopProc {
	close(s.stopCh)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc.pid == 0 || !leaderRunning(s.proc.pid) {
		return nil
	}
	return []desktopProc{s.proc}
}

// agentCommand runs a program as the agent user with env and the given
// standard input.
type agentCommand func(acct account, env []string, stdin []byte, name string, args ...string) error

// runAsAgent is the agentCommand of the guest.
func runAsAgent(acct account, env []string, stdin []byte, name string, args ...string) error {
	cmd := exec.Command(name, args...) //nolint:gosec // G204: fixed programs, arguments built by the guest
	cmd.Env = env
	cmd.Dir = acct.home
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: acct.uid, Gid: acct.gid}}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %v: %w: %s", name, args, err, bytes.TrimSpace(out))
	}
	return nil
}

// importChromeCAs adds the certificates of the forwarded CA bundle at bundle
// (Config.CABundle; empty without one) to the NSS database Chrome reads in
// the agent's home, creating the database when it is missing. Every step runs
// as the agent user: the home is the agent's, so root must not follow paths
// in it. Adding a certificate again replaces it.
func importChromeCAs(bundle string, acct account, env []string, run agentCommand) error {
	if bundle == "" {
		return nil
	}
	pemBytes, err := os.ReadFile(bundle) //nolint:gosec // G304: the host-forwarded CA bundle path
	if err != nil {
		return fmt.Errorf("read the CA bundle: %w", err)
	}
	var certs []*pem.Block
	for rest := pemBytes; ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			certs = append(certs, block)
		}
	}
	if len(certs) == 0 {
		return nil
	}
	db := filepath.Join(acct.home, chromeNSSDir)
	if err := run(acct, env, nil, "mkdir", "-p", "-m", "0700", db); err != nil {
		return fmt.Errorf("create the NSS database directory: %w", err)
	}
	if _, err := os.Stat(filepath.Join(db, "cert9.db")); err != nil {
		if err := run(acct, env, nil, "certutil", "-N", "--empty-password", "-d", "sql:"+db); err != nil {
			return fmt.Errorf("create the NSS database: %w", err)
		}
	}
	for _, c := range certs {
		sum := sha256.Sum256(c.Bytes)
		name := fmt.Sprintf("jailoc CA %x", sum[:8])
		if err := run(acct, env, pem.EncodeToMemory(c), "certutil", "-A", "-d", "sql:"+db, "-n", name, "-t", "C,,", "-a"); err != nil {
			return fmt.Errorf("add %s: %w", name, err)
		}
	}
	return nil
}
