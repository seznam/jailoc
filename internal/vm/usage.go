package vm

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"syscall"
)

// Usage is the host disk space a file tree takes.
type Usage struct {
	// Allocated counts the blocks the files occupy on the host, so a sparse
	// disk image adds only the blocks its guest has written.
	Allocated int64 `json:"allocated_bytes"`
	// Apparent is the sum of the file sizes.
	Apparent int64 `json:"apparent_bytes"`
	// Unreadable counts directories that could not be listed and entries
	// that could not be examined; their sizes are missing from the totals.
	Unreadable int `json:"unreadable_dirs,omitempty"`
}

// Add adds o to u.
func (u *Usage) Add(o Usage) {
	u.Allocated += o.Allocated
	u.Apparent += o.Apparent
	u.Unreadable += o.Unreadable
}

// Sub returns u minus o, clamped at zero: files may change between the two
// measurements.
func (u Usage) Sub(o Usage) Usage {
	return Usage{
		Allocated:  max(u.Allocated-o.Allocated, 0),
		Apparent:   max(u.Apparent-o.Apparent, 0),
		Unreadable: u.Unreadable,
	}
}

// DiskUsage measures the files under paths like du: symlinks are not
// followed (except a path that is itself a symlink), hard-linked files count
// once, and missing paths count as empty.
func DiskUsage(paths ...string) (Usage, error) {
	var u Usage
	type inode struct {
		dev any // dev_t width differs between platforms
		ino uint64
	}
	seen := map[inode]bool{}
	for _, root := range paths {
		resolved, err := filepath.EvalSymlinks(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Usage{}, fmt.Errorf("resolve %s: %w", root, err)
		}
		err = filepath.WalkDir(resolved, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				switch {
				case errors.Is(err, fs.ErrNotExist):
					return nil // removed while walking, e.g. a rotated log
				case d != nil && d.IsDir() && errors.Is(err, fs.ErrPermission):
					u.Unreadable++
					return fs.SkipDir
				}
				return err
			}
			info, err := d.Info()
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return nil
			case errors.Is(err, fs.ErrPermission):
				// In a directory that may be listed but not searched.
				u.Unreadable++
				return nil
			case err != nil:
				return fmt.Errorf("stat %s: %w", path, err)
			}
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				u.Allocated += info.Size()
				u.Apparent += info.Size()
				return nil
			}
			if !d.IsDir() && st.Nlink > 1 {
				key := inode{st.Dev, st.Ino}
				if seen[key] {
					return nil
				}
				seen[key] = true
			}
			u.Allocated += st.Blocks * 512 // st_blocks counts 512-byte units
			u.Apparent += info.Size()
			return nil
		})
		if err != nil {
			return Usage{}, fmt.Errorf("measure %s: %w", root, err)
		}
	}
	return u, nil
}
