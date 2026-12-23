//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package binary

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type openResult struct {
	file *os.File
	err  error
}

// openWithin fails the test instead of hanging when open blocks.
func openWithin(t *testing.T, f fetcher, dir, rawURL, hash string) *os.File {
	t.Helper()
	done := make(chan openResult, 1)
	go func() {
		file, err := open(context.Background(), f, dir, rawURL, hash)
		done <- openResult{file, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("open: %v", res.err)
		}
		t.Cleanup(func() { _ = res.file.Close() })
		return res.file
	case <-time.After(10 * time.Second):
		t.Fatal("open blocked on the cache entry")
		return nil
	}
}

func TestOpenReplacesFIFOCacheEntryWithoutBlocking(t *testing.T) {
	t.Parallel()
	content := []byte("genuine")
	hash, name := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	file := openWithin(t, f, dir, ts.URL, hash)

	if got := readAll(t, file); !bytes.Equal(got, content) {
		t.Errorf("content = %q, want %q", got, content)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1", n)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Errorf("cache entry = %v, %v; want a regular file", info, err)
	}
}

func TestOpenReplacesSymlinkCacheEntry(t *testing.T) {
	t.Parallel()
	content := []byte("genuine")
	hash, name := digestOf(content)
	var hits atomic.Int32
	ts, f := contentServer(t, content, &hits)
	dir := t.TempDir()
	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "target")
	if err := os.WriteFile(target, content, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}

	file := openWithin(t, f, dir, ts.URL, hash)

	if got := readAll(t, file); !bytes.Equal(got, content) {
		t.Errorf("content = %q, want %q", got, content)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server hits = %d, want 1 (symlink must not be served)", n)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Errorf("cache entry = %v, %v; want a regular file", info, err)
	}
	if got, err := fs.ReadFile(os.DirFS(targetDir), "target"); err != nil || !bytes.Equal(got, content) {
		t.Errorf("symlink target = %q, %v; want untouched", got, err)
	}
}
