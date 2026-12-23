//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package binary

import "os"

// openCacheEntry opens name inside dir read-only. Without O_NOFOLLOW and
// O_NONBLOCK the fstat check in hashMatches is the only guard on this platform.
func openCacheEntry(dir, name string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Open(name)
}

func isSymlinkOpenError(error) bool { return false }
