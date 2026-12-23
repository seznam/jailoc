//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package binary

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// openCacheEntry opens name inside dir read-only without following a symlink
// and without blocking on a FIFO or device. It goes through syscall.Open
// because os.Root resolves a final-component symlink itself.
func openCacheEntry(dir, name string) (*os.File, error) {
	path := filepath.Join(dir, name)
	const flags = syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_NONBLOCK | syscall.O_NOFOLLOW
	for {
		fd, err := syscall.Open(path, flags, 0)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		return os.NewFile(uintptr(fd), path), nil
	}
}

// isSymlinkOpenError reports that O_NOFOLLOW refused a symlink (ELOOP on
// Linux, macOS and the other BSDs; EMLINK on FreeBSD).
func isSymlinkOpenError(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK)
}
