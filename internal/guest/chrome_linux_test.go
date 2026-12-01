package guest

import (
	"errors"
	"os"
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
		})
	}
}

func TestChromeLoopStopsWhileRunning(t *testing.T) {
	t.Parallel()
	f := &fakeChrome{runs: []int{1 << 30}, maxStarts: 1}
	f.loop().run(discardLogger(), make(chan struct{}))
	if f.starts != 1 || len(f.backoff) != 0 {
		t.Errorf("starts = %d, backoff waits = %v; want one start and no restart", f.starts, f.backoff)
	}
}

func TestImportChromeCAs(t *testing.T) {
	t.Parallel()
	type call struct {
		args  string
		stdin bool
	}
	record := func(calls *[]call) agentCommand {
		return func(_ account, _ []string, stdin []byte, name string, args ...string) error {
			*calls = append(*calls, call{name + " " + strings.Join(args, " "), len(stdin) > 0})
			return nil
		}
	}
	t.Run("no bundle", func(t *testing.T) {
		t.Parallel()
		var calls []call
		if err := importChromeCAs("", account{home: t.TempDir()}, nil, record(&calls)); err != nil || len(calls) != 0 {
			t.Errorf("err = %v, calls = %v; want nothing done", err, calls)
		}
	})
	t.Run("new database", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		bundle := filepath.Join(t.TempDir(), "ca.crt")
		content := append(testCertPEM(t, "one"), testCertPEM(t, "two")...)
		if err := os.WriteFile(bundle, content, 0o600); err != nil {
			t.Fatal(err)
		}
		var calls []call
		if err := importChromeCAs(bundle, account{home: home}, nil, record(&calls)); err != nil {
			t.Fatal(err)
		}
		db := filepath.Join(home, ".pki/nssdb")
		if len(calls) != 4 {
			t.Fatalf("calls = %v, want mkdir, create and two adds", calls)
		}
		if want := "mkdir -p -m 0700 " + db; calls[0].args != want {
			t.Errorf("call 0 = %q, want %q", calls[0].args, want)
		}
		if want := "certutil -N --empty-password -d sql:" + db; calls[1].args != want {
			t.Errorf("call 1 = %q, want %q", calls[1].args, want)
		}
		for _, c := range calls[2:] {
			if !strings.HasPrefix(c.args, "certutil -A -d sql:"+db+" -n jailoc CA ") || !strings.HasSuffix(c.args, " -t C,, -a") || !c.stdin {
				t.Errorf("add call = %+v, want a certutil -A of one certificate on stdin", c)
			}
		}
		if calls[2].args == calls[3].args {
			t.Errorf("both certificates got the nickname of %q", calls[2].args)
		}
	})
	t.Run("existing database", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		db := filepath.Join(home, ".pki/nssdb")
		if err := os.MkdirAll(db, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(db, "cert9.db"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		bundle := filepath.Join(t.TempDir(), "ca.crt")
		if err := os.WriteFile(bundle, testCertPEM(t, "one"), 0o600); err != nil {
			t.Fatal(err)
		}
		var calls []call
		if err := importChromeCAs(bundle, account{home: home}, nil, record(&calls)); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 2 || strings.Contains(calls[1].args, " -N ") {
			t.Errorf("calls = %v, want mkdir and one add, no database creation", calls)
		}
	})
	t.Run("command failure", func(t *testing.T) {
		t.Parallel()
		bundle := filepath.Join(t.TempDir(), "ca.crt")
		if err := os.WriteFile(bundle, testCertPEM(t, "one"), 0o600); err != nil {
			t.Fatal(err)
		}
		fail := func(account, []string, []byte, string, ...string) error { return errors.New("boom") }
		if err := importChromeCAs(bundle, account{home: t.TempDir()}, nil, fail); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Errorf("err = %v, want the command failure", err)
		}
	})
}
