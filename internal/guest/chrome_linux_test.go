package guest

import (
	"context"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestChromeSpec(t *testing.T) {
	t.Parallel()
	s := chromeSpec("/home/agent")
	want := []string{
		"/opt/google/chrome/google-chrome",
		"--user-data-dir=/home/agent/.local/share/jailoc/chrome",
		"--remote-debugging-port=9222",
		"--remote-debugging-address=127.0.0.1",
		"--no-first-run", "--no-default-browser-check",
		"--password-store=basic",
	}
	if !slices.Equal(s.argv, want) {
		t.Errorf("argv = %q, want %q", s.argv, want)
	}
	for _, a := range s.argv {
		if strings.Contains(a, "sandbox") {
			t.Errorf("argv changes the sandbox: %q", a)
		}
	}
	if s.name != "chrome" || s.ready == nil {
		t.Errorf("spec = %q with ready %v, want chrome with a CDP probe", s.name, s.ready != nil)
	}
}

func TestChromeBackoff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		prev, ran time.Duration
		want      time.Duration
	}{
		{"first restart", 0, 0, time.Second},
		{"quick exit doubles", time.Second, 2 * time.Second, 2 * time.Second},
		{"keeps doubling", 8 * time.Second, 0, 16 * time.Second},
		{"capped", 16 * time.Second, 0, 30 * time.Second},
		{"stays capped", 30 * time.Second, 0, 30 * time.Second},
		{"stable run resets", 30 * time.Second, time.Minute, time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := chromeBackoff(tt.prev, tt.ran); got != tt.want {
				t.Errorf("chromeBackoff(%s, %s) = %s, want %s", tt.prev, tt.ran, got, tt.want)
			}
		})
	}
}

// fakeChrome drives chromeLoop with a clock that wait advances. Each start
// runs for the next entry of runs (in polls); a negative entry fails the
// start.
type fakeChrome struct {
	now     time.Time
	runs    []int
	starts  int
	polls   map[int]int
	backoff []time.Duration
	// maxStarts stops the loop at its first wait after this many starts.
	maxStarts int
	// reaped are the PIDs whose process group the loop ended.
	reaped []int
}

func (f *fakeChrome) loop() chromeLoop {
	f.polls = map[int]int{}
	return chromeLoop{
		start: func() (int, error) {
			f.starts++
			if f.runs[f.starts-1] < 0 {
				return 0, errors.New("start failed")
			}
			return f.starts, nil
		},
		running: func(pid int) bool { return f.polls[pid] < f.runs[pid-1] },
		reap:    func(pid int) { f.reaped = append(f.reaped, pid) },
		ready:   func() error { return nil },
		now:     func() time.Time { return f.now },
		wait: func(_ <-chan struct{}, d time.Duration) bool {
			if f.starts >= f.maxStarts {
				return false
			}
			if d == chromePollEvery {
				f.polls[f.starts]++
			} else {
				f.backoff = append(f.backoff, d)
			}
			f.now = f.now.Add(d)
			return true
		},
	}
}

func TestChromeLoopRestarts(t *testing.T) {
	t.Parallel()
	stable := int(chromeStableAfter / chromePollEvery)
	tests := []struct {
		name string
		runs []int
		want []time.Duration
	}{
		{"exits at once", []int{0, 0, 0, 0}, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}},
		{"failed starts back off too", []int{-1, -1, 0, 0}, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}},
		{"stable run resets the backoff", []int{0, 0, stable, 0}, []time.Duration{time.Second, 2 * time.Second, time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeChrome{runs: tt.runs, maxStarts: len(tt.runs)}
			f.loop().run(discardLogger(), make(chan struct{}))
			if f.starts != len(tt.runs) {
				t.Errorf("starts = %d, want %d", f.starts, len(tt.runs))
			}
			if !slices.Equal(f.backoff, tt.want) {
				t.Errorf("backoff waits = %v, want %v", f.backoff, tt.want)
			}
			// Every Chrome that started and exited has its group ended.
			var exited []int
			for pid, run := range tt.runs {
				if run >= 0 {
					exited = append(exited, pid+1)
				}
			}
			if !slices.Equal(f.reaped, exited) {
				t.Errorf("reaped groups = %v, want %v", f.reaped, exited)
			}
		})
	}
}

func TestChromeLoopStopsWhileRunning(t *testing.T) {
	t.Parallel()
	f := &fakeChrome{runs: []int{1 << 30}, maxStarts: 1}
	f.loop().run(discardLogger(), make(chan struct{}))
	if f.starts != 1 || len(f.backoff) != 0 || len(f.reaped) != 0 {
		t.Errorf("starts = %d, backoff waits = %v, reaped = %v; want one start, no restart and the running group left to halt", f.starts, f.backoff, f.reaped)
	}
}

func TestSyncChromeCAs(t *testing.T) {
	t.Parallel()
	type call struct {
		args  string
		stdin bool
	}
	// record answers certutil -L with listing and records every call.
	record := func(calls *[]call, listing string) agentCommand {
		return func(_ account, _ []string, stdin []byte, name string, args ...string) ([]byte, error) {
			*calls = append(*calls, call{name + " " + strings.Join(args, " "), len(stdin) > 0})
			if name == "certutil" && args[0] == "-L" {
				return []byte(listing), nil
			}
			return nil, nil
		}
	}
	writeBundle := func(t *testing.T, content []byte) string {
		t.Helper()
		bundle := filepath.Join(t.TempDir(), "ca.crt")
		if err := os.WriteFile(bundle, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return bundle
	}
	// existingDB is a home whose NSS database exists.
	existingDB := func(t *testing.T) (home, db string) {
		t.Helper()
		home = t.TempDir()
		db = filepath.Join(home, ".pki/nssdb")
		if err := os.MkdirAll(db, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(db, "cert9.db"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return home, db
	}
	listingOf := func(names ...string) string {
		out := "\nCertificate Nickname                                         Trust Attributes\n                                                             SSL,S/MIME,JAR/XPI\n\n"
		for _, n := range names {
			out += fmt.Sprintf("%-60s C,,\n", n)
		}
		return out
	}
	one, two := testCertPEM(t, "one"), testCertPEM(t, "two")
	nameOf := func(pemBytes []byte) string {
		block, _ := pem.Decode(pemBytes)
		sum := sha256.Sum256(block.Bytes)
		return fmt.Sprintf("jailoc CA %x", sum[:8])
	}

	t.Run("no bundle and no database", func(t *testing.T) {
		t.Parallel()
		var calls []call
		if err := syncChromeCAs("", account{home: t.TempDir()}, nil, record(&calls, "")); err != nil || len(calls) != 0 {
			t.Errorf("err = %v, calls = %v; want nothing done", err, calls)
		}
	})
	t.Run("new database", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		var calls []call
		if err := syncChromeCAs(writeBundle(t, append(slices.Clone(one), two...)), account{home: home}, nil, record(&calls, listingOf())); err != nil {
			t.Fatal(err)
		}
		db := filepath.Join(home, ".pki/nssdb")
		want := []string{
			"mkdir -p -m 0700 " + db,
			"certutil -N --empty-password -d sql:" + db,
			"certutil -L -d sql:" + db,
			"certutil -A -d sql:" + db + " -n " + nameOf(one) + " -t C,, -a",
			"certutil -A -d sql:" + db + " -n " + nameOf(two) + " -t C,, -a",
		}
		var got []string
		for _, c := range calls {
			got = append(got, c.args)
			if strings.Contains(c.args, " -A ") != c.stdin {
				t.Errorf("call %q: stdin = %v, want a certificate only for an add", c.args, c.stdin)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("calls = %q\nwant    %q", got, want)
		}
	})
	t.Run("replaced and removed roots", func(t *testing.T) {
		t.Parallel()
		home, db := existingDB(t)
		stale := "jailoc CA 0123456789abcdef"
		var calls []call
		// The database has one and a stale jailoc CA plus a certificate
		// of the user; the bundle now has one and two.
		listing := listingOf(nameOf(one), stale, "Corp Root")
		if err := syncChromeCAs(writeBundle(t, append(slices.Clone(one), two...)), account{home: home}, nil, record(&calls, listing)); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"certutil -L -d sql:" + db,
			"certutil -D -d sql:" + db + " -n " + stale,
			"certutil -A -d sql:" + db + " -n " + nameOf(two) + " -t C,, -a",
		}
		var got []string
		for _, c := range calls {
			got = append(got, c.args)
		}
		if !slices.Equal(got, want) {
			t.Errorf("calls = %q\nwant    %q", got, want)
		}
	})
	t.Run("bundle turned off", func(t *testing.T) {
		t.Parallel()
		home, db := existingDB(t)
		var calls []call
		if err := syncChromeCAs("", account{home: home}, nil, record(&calls, listingOf(nameOf(one), "Corp Root"))); err != nil {
			t.Fatal(err)
		}
		want := []string{"certutil -L -d sql:" + db, "certutil -D -d sql:" + db + " -n " + nameOf(one)}
		var got []string
		for _, c := range calls {
			got = append(got, c.args)
		}
		if !slices.Equal(got, want) {
			t.Errorf("calls = %q\nwant    %q", got, want)
		}
	})
	t.Run("command failure", func(t *testing.T) {
		t.Parallel()
		fail := func(account, []string, []byte, string, ...string) ([]byte, error) { return nil, errors.New("boom") }
		if err := syncChromeCAs(writeBundle(t, one), account{home: t.TempDir()}, nil, fail); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Errorf("err = %v, want the command failure", err)
		}
	})
}

func TestRunTracked(t *testing.T) {
	t.Parallel()
	t.Run("output", func(t *testing.T) {
		t.Parallel()
		cmd := exec.Command("sh", "-c", "echo out; echo err >&2")
		if out, err := runTracked(cmd); err != nil || string(out) != "out\n" {
			t.Errorf("runTracked = %q, %v; want stdout only", out, err)
		}
		if _, err := runTracked(exec.Command("sh", "-c", "echo bad >&2; exit 3")); err == nil || !strings.Contains(err.Error(), "bad") {
			t.Errorf("err = %v, want the failure with its stderr", err)
		}
	})
	t.Run("a stopped program is killed at its deadline", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := runTracked(exec.CommandContext(ctx, "sh", "-c", "kill -STOP $$"))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Error("a stopped program reported success")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("runTracked still waits for a stopped program after its deadline")
		}
	})
}

func TestAgentRunnerCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A halted supervisor starts no helper.
	_, err := agentRunner(ctx, time.Minute)(account{home: t.TempDir()}, nil, nil, "true")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestChromeCAs(t *testing.T) {
	t.Parallel()
	t.Run("a reload does not wait for a sync and the latest bundle wins", func(t *testing.T) {
		t.Parallel()
		started := make(chan string, 8)
		release := make(chan struct{})
		c := newChromeCAs(discardLogger(), "boot", func(ctx context.Context, bundle string) error {
			started <- bundle
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		})
		t.Cleanup(c.stop)
		c.setBundle("first")
		if got := <-started; got != "first" {
			t.Fatalf("first sync of %q, want first", got)
		}
		// Both reloads return while the first sync still blocks.
		c.setBundle("second")
		c.setBundle("third")
		close(release)
		if got := <-started; got != "third" {
			t.Errorf("next sync of %q, want the latest bundle, third", got)
		}
	})
	t.Run("stop ends a sync in progress", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		c := newChromeCAs(discardLogger(), "", func(ctx context.Context, _ string) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		})
		c.setBundle("reload")
		<-started
		stopped := make(chan struct{})
		go func() {
			c.stop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatal("stop still waits for the sync")
		}
	})
}

func TestChromeSupervisorEndsProcessGroups(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The browser process exits at once and leaves a helper in its group,
	// like Chrome's crash handler. Each start writes the helper's PID.
	spec := desktopSpec{
		name:  "chrome",
		argv:  []string{"sh", "-c", `sleep 60 & echo $! > "$$.tmp" && mv "$$.tmp" "$$.pid"`},
		ready: func() error { return nil },
	}
	run := desktopRun{env: os.Environ(), dir: dir, logDir: dir, termWait: 200 * time.Millisecond, readyWait: time.Second}
	s := startChrome(discardLogger(), spec, run, account{home: dir}, "")
	helpers := func() []int {
		files, err := filepath.Glob(filepath.Join(dir, "*.pid"))
		if err != nil {
			t.Fatal(err)
		}
		var pids []int
		for _, f := range files {
			b, err := os.ReadFile(f) //nolint:gosec // G304: test temp file
			if err != nil {
				t.Fatal(err)
			}
			pids = append(pids, atoiTrim(t, string(b)))
		}
		return pids
	}
	waitFor(t, func() bool { return len(helpers()) > 0 })
	first := helpers()[0]
	// The supervisor ends the group of a Chrome whose browser process exited.
	waitFor(t, func() bool { return !alive(first) })
	// halt hands over the group of the Chrome started last, if any, even
	// though its browser process exited as well.
	d := &desktop{procs: s.halt(), termWait: 200 * time.Millisecond}
	d.stop(discardLogger())
	for _, pid := range helpers() {
		waitFor(t, func() bool { return !alive(pid) })
	}
}
