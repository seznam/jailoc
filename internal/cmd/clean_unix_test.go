//go:build darwin || linux

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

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

	holdBuilderLock(t, dir)
	ran = false
	if err := withIdleBuilder(dir, func() error { ran = true; return nil }); !errors.Is(err, errBuilderBusy) || ran {
		t.Errorf("building builder: ran %v, err %v, want errBuilderBusy", ran, err)
	}
}

// holdBuilderLock takes the build lock of the builder in dir like a build.
func holdBuilderLock(t *testing.T, dir string) {
	t.Helper()
	lock, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: test temp dir
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: file descriptors fit in int
		t.Fatal(err)
	}
}

func TestCleanWorkspaceSkipsBusyBuilder(t *testing.T) {
	t.Parallel()
	stateDir := filepath.Join(t.TempDir(), "app")
	builder := isolatedBuilderDir(stateDir)
	if err := os.MkdirAll(builder, 0o700); err != nil {
		t.Fatal(err)
	}
	cache, wsLog := vm.CacheDiskPath(stateDir), upLogPath(stateDir)
	builderDisk, builderLog := vm.DockerDiskPath(builder), upLogPath(builder)
	for _, p := range []string{cache, wsLog, builderDisk, builderLog} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	holdBuilderLock(t, builder)
	p := cleanPlan{d: workspaceDisk{Name: "app", Configured: true, stateDir: stateDir}, parts: []diskPart{
		{Name: "cache disk", Clean: cleanCache, paths: []string{cache}},
		{Name: "builder disk", Clean: cleanBuilder, paths: []string{builderDisk}},
		{Name: "logs", Clean: cleanLogs, paths: []string{wsLog, builderLog}},
	}}
	if err := cleanWorkspace(t.Context(), p); err != nil {
		t.Fatalf("cleanWorkspace() with a busy builder = %v, want it skipped", err)
	}
	for _, gone := range []string{cache, wsLog} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still exists: %v", gone, err)
		}
	}
	for _, kept := range []string{builderDisk, builderLog} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("%s of the busy builder was deleted: %v", kept, err)
		}
	}
}

func TestStartingVM(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDir := filepath.Join(root, "workspaces", "app")
	if err := os.MkdirAll(isolatedBuilderDir(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := startingVM(root); err != nil || got != "" {
		t.Fatalf("startingVM() without starts = %q, %v, want none", got, err)
	}
	lock, err := holdStartLock(isolatedBuilderDir(stateDir), "app")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if got, err := startingVM(root); err != nil || got != isolatedBuilderDir(stateDir) {
		t.Fatalf("startingVM() while the builder starts = %q, %v, want %q", got, err, isolatedBuilderDir(stateDir))
	}
}

func TestUsedOrphan(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	old := filepath.Join(root, "old")
	if err := os.Mkdir(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, filepath.Join(root, "current")); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(filepath.Join(root, "current"))
	if err != nil {
		t.Fatal(err)
	}
	d := workspaceDisk{Name: "old", stateDir: old}
	if !usedOrphan(d, map[string]string{"current": real}) {
		t.Error("usedOrphan() = false for the target of a configured workspace's link, want true")
	}
	if usedOrphan(d, map[string]string{"other": filepath.Join(root, "other")}) {
		t.Error("usedOrphan() = true without a configured workspace using it, want false")
	}
}

func TestCleanRuntimes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	kept := filepath.Join(root, "runtime", "configured")
	stale := filepath.Join(root, "runtime", "stale")
	old := time.Now().Add(-48 * time.Hour)
	for _, dir := range []string{kept, stale} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanRuntimes(root, []string{filepath.Join(kept, "go-microvm-runner")}); err != nil {
		t.Fatalf("cleanRuntimes() = %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("runtime in the keep list was deleted: %v", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unused runtime still exists: %v", err)
	}
}
