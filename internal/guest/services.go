package guest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// ServiceLogDir holds the output logs of the services.
	ServiceLogDir = "/var/log"
	// serviceLogMax is the size at which a service log is rotated to
	// ServiceLogPath(name)+".1"; the guest root keeps writes in memory, so
	// the output of a service takes at most twice this.
	serviceLogMax = 1 << 20
	// serviceBackoffMin and serviceBackoffMax bound the wait before a service
	// is started again; the wait doubles while it keeps exiting soon after it
	// starts.
	serviceBackoffMin = time.Second
	serviceBackoffMax = 30 * time.Second
	// serviceStableAfter is how long a service must run for the next restart
	// to wait serviceBackoffMin again.
	serviceStableAfter = time.Minute
	// servicePollEvery is how often a supervisor checks that its service runs.
	servicePollEvery = 500 * time.Millisecond
	// serviceTermWait is how long a stopped service may take to exit after
	// TERM before its process group is killed.
	serviceTermWait = 5 * time.Second
	// serviceDrainWait is how long a stopped service's output may stay open
	// before its log is closed; a process that left the process group of a
	// service running without a cgroup can keep it open.
	serviceDrainWait = time.Second
	// maxServices matches the limit of the host configuration.
	maxServices = 16
)

// serviceNameRe matches service names, which become part of a file name.
var serviceNameRe = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// ServiceLogPath is the output log of the service name.
func ServiceLogPath(name string) string {
	return filepath.Join(ServiceLogDir, "jailoc-service-"+name+".log")
}

// validateServices rejects services the guest cannot run: too many, a name
// that is invalid or repeated, or an empty program.
func validateServices(services []Service) error {
	if len(services) > maxServices {
		return fmt.Errorf("services: at most %d services are allowed", maxServices)
	}
	seen := make(map[string]bool, len(services))
	for _, s := range services {
		if !serviceNameRe.MatchString(s.Name) {
			return fmt.Errorf("services: invalid name %q", s.Name)
		}
		if seen[s.Name] {
			return fmt.Errorf("services: name %q is listed twice", s.Name)
		}
		seen[s.Name] = true
		if len(s.Argv) == 0 || s.Argv[0] == "" {
			return fmt.Errorf("service %q: no program", s.Name)
		}
		for _, arg := range s.Argv {
			if strings.ContainsRune(arg, 0) {
				return fmt.Errorf("service %q: argument contains a NUL byte", s.Name)
			}
		}
	}
	return nil
}

// sameService reports whether a and b run the same command.
func sameService(a, b Service) bool {
	if a.Name != b.Name || len(a.Argv) != len(b.Argv) {
		return false
	}
	for i := range a.Argv {
		if a.Argv[i] != b.Argv[i] {
			return false
		}
	}
	return true
}

// serviceBackoff returns the wait before a service is started again after it
// ran for ran, given the previous wait prev (0 before the first restart). A
// service that ran for serviceStableAfter or more waits serviceBackoffMin
// again.
func serviceBackoff(prev, ran time.Duration) time.Duration {
	if prev == 0 || ran >= serviceStableAfter {
		return serviceBackoffMin
	}
	return min(prev*2, serviceBackoffMax)
}

// rotatingLog is the output log of a service. It appends to path and, once a
// write would take it past limit, moves it to path+".1" and starts afresh.
// Each file is created with mode 0640 and handed to the agent user by chown,
// which tests leave unset.
type rotatingLog struct {
	path  string
	limit int64
	chown func(path string) error

	mu     sync.Mutex
	f      *os.File
	size   int64
	closed bool
}

func newRotatingLog(path string, limit int64, chown func(string) error) *rotatingLog {
	return &rotatingLog{path: path, limit: limit, chown: chown}
}

// Write appends p, rotating first when the file would grow past the limit. A
// closed log drops p. Errors are reported but leave the log usable.
func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return len(p), nil
	}
	if l.f == nil {
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	if l.size > 0 && l.size+int64(len(p)) > l.limit {
		_ = l.f.Close()
		l.f = nil
		if err := os.Rename(l.path, l.path+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, fmt.Errorf("rotate %s: %w", l.path, err)
		}
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	if err != nil {
		return n, fmt.Errorf("write %s: %w", l.path, err)
	}
	return n, nil
}

func (l *rotatingLog) open() error {
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil { //nolint:gosec // G301: standard log directory
		return fmt.Errorf("create log dir: %w", err)
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640) //nolint:gosec // G304: ServiceLogPath of a validated name
	if err != nil {
		return fmt.Errorf("open %s: %w", l.path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat %s: %w", l.path, err)
	}
	if l.chown != nil {
		if err := l.chown(l.path); err != nil {
			_ = f.Close()
			return err
		}
	}
	l.f, l.size = f, info.Size()
	return nil
}

// Close closes the file; later writes are dropped.
func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	if err != nil {
		return fmt.Errorf("close %s: %w", l.path, err)
	}
	return nil
}
