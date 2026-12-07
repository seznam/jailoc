package vm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiskUsage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.WriteFile(data, make([]byte, 8<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(data, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	sparse := filepath.Join(dir, "sparse.img")
	f, err := os.Create(sparse) //nolint:gosec // G304: test temp dir
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("hard links count once", func(t *testing.T) {
		t.Parallel()
		u, err := DiskUsage(data, filepath.Join(dir, "link"))
		if err != nil {
			t.Fatalf("DiskUsage() = %v", err)
		}
		if u.Apparent != 8<<10 {
			t.Fatalf("Apparent = %d, want %d", u.Apparent, 8<<10)
		}
		if u.Allocated < 8<<10 {
			t.Fatalf("Allocated = %d, want at least %d", u.Allocated, 8<<10)
		}
	})
	t.Run("sparse file allocates less than its size", func(t *testing.T) {
		t.Parallel()
		u, err := DiskUsage(sparse)
		if err != nil {
			t.Fatalf("DiskUsage() = %v", err)
		}
		if u.Apparent != 1<<30 || u.Allocated >= u.Apparent {
			t.Fatalf("DiskUsage() = %+v, want apparent 1 GiB and fewer allocated bytes", u)
		}
	})
	t.Run("missing path is empty", func(t *testing.T) {
		t.Parallel()
		u, err := DiskUsage(filepath.Join(dir, "missing"))
		if err != nil || u != (Usage{}) {
			t.Fatalf("DiskUsage() = %+v, %v, want zero usage", u, err)
		}
	})
	t.Run("symlinked root is followed", func(t *testing.T) {
		t.Parallel()
		link := filepath.Join(t.TempDir(), "state")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		u, err := DiskUsage(link)
		if err != nil {
			t.Fatalf("DiskUsage() = %v", err)
		}
		if u.Apparent < 1<<30+8<<10 {
			t.Fatalf("Apparent = %d, want the whole directory", u.Apparent)
		}
	})
}
