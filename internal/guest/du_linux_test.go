//go:build linux

package guest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestDuReport(t *testing.T) {
	t.Parallel()
	cache := filepath.Join(t.TempDir(), ".cache")
	for name, size := range map[string]int{"go-mod/a": 64 << 10, "npm/b": 8 << 10, "pip/c": 0} {
		path := filepath.Join(cache, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := duReport(cache, os.TempDir(), filepath.Join(t.TempDir(), "docker"))
	if err != nil {
		t.Fatalf("duReport() = %v", err)
	}
	if _, ok := r.Filesystems["docker"]; ok {
		t.Errorf("Filesystems has docker without a Docker mount: %+v", r.Filesystems)
	}
	for _, name := range []string{"cache", "tmp"} {
		if u, ok := r.Filesystems[name]; !ok || u.CapacityBytes == 0 {
			t.Errorf("Filesystems[%q] = %+v, %v", name, u, ok)
		}
	}
	if len(r.Cache) != 3 || r.Cache[0].Name != "go-mod" || r.Cache[1].Name != "npm" || r.Cache[0].AllocatedBytes < 64<<10 {
		t.Fatalf("Cache = %+v, want go-mod, npm, pip largest first", r.Cache)
	}
	var out bytes.Buffer
	if err := json.NewEncoder(&out).Encode(r); err != nil {
		t.Fatal(err)
	}
	var back DuReport
	if err := json.Unmarshal(out.Bytes(), &back); err != nil || len(back.Cache) != 3 {
		t.Fatalf("round trip %s = %+v, %v", out.String(), back, err)
	}
}

func TestDuReportWithoutCache(t *testing.T) {
	t.Parallel()
	r, err := duReport(filepath.Join(t.TempDir(), "missing"), os.TempDir(), filepath.Join(t.TempDir(), "docker"))
	if err != nil {
		t.Fatalf("duReport() = %v", err)
	}
	if _, ok := r.Filesystems["cache"]; ok || len(r.Cache) != 0 {
		t.Fatalf("duReport() = %+v, want no cache usage", r)
	}
}

func TestLargestEntries(t *testing.T) {
	t.Parallel()
	in := []DuEntry{{"b", 1}, {"a", 1}, {"c", 3}}
	got := largestEntries(in, 2)
	if len(got) != 2 || got[0].Name != "c" || got[1].Name != "a" {
		t.Fatalf("largestEntries() = %+v", got)
	}
}

func TestAllocatedBytesSkipsUnsearchableDir(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o400); err != nil { //nolint:gosec // G302: listable but not searchable on purpose
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: let TempDir remove it
	if _, err := allocatedBytes(root); err != nil {
		t.Fatalf("allocatedBytes() = %v, want the unsearchable entries skipped", err)
	}
}
