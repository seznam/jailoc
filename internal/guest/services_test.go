package guest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateServices(t *testing.T) {
	t.Parallel()
	many := make([]Service, maxServices+1)
	for i := range many {
		many[i] = Service{Name: "s" + strings.Repeat("x", i), Argv: []string{"true"}}
	}
	tests := []struct {
		name    string
		in      []Service
		wantErr string
	}{
		{name: "none"},
		{name: "valid", in: []Service{{Name: "orca", Argv: []string{"orca-ide", "serve"}}, {Name: "dev-2", Argv: []string{"x"}}}},
		{name: "bad name", in: []Service{{Name: "../x", Argv: []string{"x"}}}, wantErr: "invalid name"},
		{name: "empty name", in: []Service{{Argv: []string{"x"}}}, wantErr: "invalid name"},
		{name: "duplicate", in: []Service{{Name: "a", Argv: []string{"x"}}, {Name: "a", Argv: []string{"y"}}}, wantErr: "listed twice"},
		{name: "no program", in: []Service{{Name: "a"}}, wantErr: "no program"},
		{name: "empty program", in: []Service{{Name: "a", Argv: []string{""}}}, wantErr: "no program"},
		{name: "nul", in: []Service{{Name: "a", Argv: []string{"x", "a\x00b"}}}, wantErr: "NUL"},
		{name: "too many", in: many, wantErr: "at most"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateServices(tt.in)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateServices: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateServices error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestServiceBackoff(t *testing.T) {
	t.Parallel()
	tests := []struct {
		prev, ran, want time.Duration
	}{
		{0, 0, serviceBackoffMin},
		{time.Second, time.Second, 2 * time.Second},
		{16 * time.Second, 0, serviceBackoffMax},
		{serviceBackoffMax, 0, serviceBackoffMax},
		{serviceBackoffMax, serviceStableAfter, serviceBackoffMin},
	}
	for _, tt := range tests {
		if got := serviceBackoff(tt.prev, tt.ran); got != tt.want {
			t.Errorf("serviceBackoff(%s, %s) = %s, want %s", tt.prev, tt.ran, got, tt.want)
		}
	}
}

func TestSameService(t *testing.T) {
	t.Parallel()
	a := Service{Name: "a", Argv: []string{"x", "y"}}
	tests := []struct {
		b    Service
		want bool
	}{
		{Service{Name: "a", Argv: []string{"x", "y"}}, true},
		{Service{Name: "b", Argv: []string{"x", "y"}}, false},
		{Service{Name: "a", Argv: []string{"x"}}, false},
		{Service{Name: "a", Argv: []string{"x", "z"}}, false},
	}
	for _, tt := range tests {
		if got := sameService(a, tt.b); got != tt.want {
			t.Errorf("sameService(%v, %v) = %v, want %v", a, tt.b, got, tt.want)
		}
	}
}

func TestServiceLogPath(t *testing.T) {
	t.Parallel()
	if got, want := ServiceLogPath("orca"), "/var/log/jailoc-service-orca.log"; got != want {
		t.Errorf("ServiceLogPath = %q, want %q", got, want)
	}
}

func TestRotatingLog(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "logs", "svc.log")
	var chowned []string
	l := newRotatingLog(path, 10, func(p string) error {
		chowned = append(chowned, p)
		return nil
	})
	for _, s := range []string{"1234", "5678", "abcd", "x"} {
		if _, err := l.Write([]byte(s)); err != nil {
			t.Fatalf("Write(%q): %v", s, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n, err := l.Write([]byte("dropped")); err != nil || n != len("dropped") {
		t.Fatalf("Write after Close = %d, %v; want the write dropped without error", n, err)
	}
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p) //nolint:gosec // G304: test path
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read(path + ".1"); got != "12345678" {
		t.Errorf("rotated log = %q, want %q", got, "12345678")
	}
	if got := read(path); got != "abcdx" {
		t.Errorf("log = %q, want %q", got, "abcdx")
	}
	if len(chowned) != 2 || chowned[0] != path || chowned[1] != path {
		t.Errorf("chowned = %v, want the log twice (first open and after rotation)", chowned)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode&0o007 != 0 {
		t.Errorf("log mode = %v, want no access for others", mode)
	}
}

func TestRotatingLogAppendsToExisting(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "svc.log")
	if err := os.WriteFile(path, []byte("12345678"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := newRotatingLog(path, 10, nil)
	if _, err := l.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	// The existing size counts toward the limit, so the write rotates.
	b, err := os.ReadFile(path + ".1") //nolint:gosec // G304: test path
	if err != nil || string(b) != "12345678" {
		t.Fatalf("rotated log = %q, %v; want the earlier content", b, err)
	}
}
