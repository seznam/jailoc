//go:build linux

package guest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Du writes the DuReport of the session user's ~/.cache, /tmp and Docker's
// data directory to w as JSON.
func Du(w io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("du: %w", err)
	}
	r, err := duReport(filepath.Join(home, ".cache"), tmpDir, dockerDataDir)
	if err != nil {
		return fmt.Errorf("du: %w", err)
	}
	if err := json.NewEncoder(w).Encode(r); err != nil {
		return fmt.Errorf("du: %w", err)
	}
	return nil
}

func duReport(cacheDir, tmp, docker string) (DuReport, error) {
	r := DuReport{Filesystems: map[string]TmpUsage{}, Cache: []DuEntry{}}
	fsDirs := map[string]string{"cache": cacheDir, "tmp": tmp}
	mounted, err := isMountPoint(docker)
	if err != nil {
		return r, err
	}
	if mounted {
		fsDirs["docker"] = docker
	}
	for name, dir := range fsDirs {
		u, err := statfsUsage(dir)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return r, err
		}
		r.Filesystems[name] = u
	}
	entries, err := os.ReadDir(cacheDir)
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, fmt.Errorf("read %s: %w", cacheDir, err)
	}
	for _, e := range entries {
		n, err := allocatedBytes(filepath.Join(cacheDir, e.Name()))
		if err != nil {
			return r, err
		}
		r.Cache = append(r.Cache, DuEntry{Name: e.Name(), AllocatedBytes: n})
	}
	r.Cache = largestEntries(r.Cache, DuMaxEntries)
	return r, nil
}

// statfsUsage returns the usage of the file system dir is on.
func statfsUsage(dir string) (TmpUsage, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return TmpUsage{}, fmt.Errorf("statfs %s: %w", dir, err)
	}
	// Block counts are in units of the fragment size.
	bsize := st.Frsize
	if bsize <= 0 {
		bsize = st.Bsize
	}
	return tmpUsage(st.Blocks, st.Bfree, st.Bavail, uint64(max(bsize, 0))), nil //nolint:gosec // G115: clamped to zero
}

// isMountPoint reports whether dir exists on another device than its parent.
func isMountPoint(dir string) (bool, error) {
	var st, parent unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, fmt.Errorf("stat %s: %w", dir, err)
	}
	if err := unix.Stat(filepath.Dir(dir), &parent); err != nil {
		return false, fmt.Errorf("stat %s: %w", filepath.Dir(dir), err)
	}
	return st.Dev != parent.Dev, nil
}

// allocatedBytes sums the blocks of the files under root, counting hard
// links once and skipping what the session user cannot read or what
// disappears while it walks.
func allocatedBytes(root string) (uint64, error) {
	type inode struct{ dev, ino uint64 }
	seen := map[inode]bool{}
	var total uint64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			return err
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				// Gone, or in a directory the user may list but not search.
				return nil
			}
			return fmt.Errorf("lstat %s: %w", path, err)
		}
		if !d.IsDir() && st.Nlink > 1 {
			key := inode{st.Dev, st.Ino}
			if seen[key] {
				return nil
			}
			seen[key] = true
		}
		total += uint64(max(st.Blocks, 0)) * 512 //nolint:gosec // G115: clamped to zero; st_blocks counts 512-byte units
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("measure %s: %w", root, err)
	}
	return total, nil
}
