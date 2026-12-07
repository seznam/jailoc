//go:build darwin || linux

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/seznam/jailoc/internal/vm"
)

func TestCleanable(t *testing.T) {
	t.Parallel()
	used := vm.Usage{Allocated: 4096, Apparent: 10}
	parts := []diskPart{
		{Name: "agent state", Usage: used},
		{Name: "cache disk", Clean: cleanCache, Usage: used},
		{Name: "docker disk", Clean: cleanDocker, Usage: used},
		{Name: "sparse tmp disk", Clean: cleanTmp, Usage: vm.Usage{Apparent: 1 << 30}},
		{Name: "logs", Clean: cleanLogs},
		{Name: "other", Usage: used},
	}
	opts := cleanOptions{categories: map[string]bool{cleanCache: true, cleanDocker: false, cleanTmp: true, cleanLogs: true}}
	var got []string
	for _, p := range cleanable(parts, opts) {
		got = append(got, p.Name)
	}
	want := []string{"cache disk", "sparse tmp disk"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("cleanable = %v, want %v", got, want)
	}
}

func TestRemovePaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "cache.img")
	tree := filepath.Join(dir, "legacy-home")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "sub", "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removePaths([]string{file, tree, filepath.Join(dir, "missing")}); err != nil {
		t.Fatalf("removePaths: %v", err)
	}
	for _, p := range []string{file, tree} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists: %v", p, err)
		}
	}
}

func TestWithIdleBuilder(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "builder")
	ran := false
	if err := withIdleBuilder(dir, func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("idle builder: ran %v, err %v", ran, err)
	}

	lock, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: test temp dir
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: file descriptors fit in int
		t.Fatal(err)
	}
	ran = false
	if err := withIdleBuilder(dir, func() error { ran = true; return nil }); !errors.Is(err, errBuilderBusy) || ran {
		t.Errorf("building builder: ran %v, err %v, want errBuilderBusy", ran, err)
	}
}
