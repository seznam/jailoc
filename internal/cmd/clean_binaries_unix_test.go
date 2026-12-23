//go:build darwin || linux

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/config"
)

// binHash is the cache name of the digest made of the character c.
func binHash(c string) string { return strings.Repeat(c, 64) }

// seedCacheFile writes a cache file name with mtime age ago.
func seedCacheFile(t *testing.T, dir, name string, age time.Duration) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Now().Add(-age)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertExists(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if want && err != nil {
		t.Errorf("%s was deleted: %v", path, err)
	}
	if !want && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s still exists: %v", path, err)
	}
}

func TestConfiguredBinaryHashes(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Defaults: config.Defaults{Binaries: []config.Binary{
			{URL: "https://example.com/a", Hash: "sha256:" + binHash("a")},
		}},
		Workspaces: map[string]config.Workspace{
			"one": {Binaries: []config.Binary{
				{URL: "https://example.com/a2", Hash: "sha256:" + binHash("b")}, // overrides a
				{Name: "gone"}, // removal: no hash
			}},
			"two": {Binaries: []config.Binary{
				{URL: "https://example.com/c", Hash: "SHA256:" + strings.ToUpper(binHash("c"))},
			}},
		},
	}
	got, err := configuredBinaryHashes(cfg)
	if err != nil {
		t.Fatalf("configuredBinaryHashes() = %v", err)
	}
	for _, c := range []string{"a", "b", "c"} {
		if !got[binHash(c)] {
			t.Errorf("hash %s is not protected: %v", c, got)
		}
	}
	if len(got) != 3 {
		t.Errorf("protected hashes = %v, want exactly a, b and c", got)
	}

	bad := &config.Config{Defaults: config.Defaults{Binaries: []config.Binary{{URL: "https://example.com/x", Hash: "sha256:nothex"}}}}
	if got, err := configuredBinaryHashes(bad); err == nil {
		t.Errorf("configuredBinaryHashes(invalid hash) = %v, want an error so nothing is pruned", got)
	}
}

func TestCleanBinaryCache(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "binaries", "sha256")
	old := 48 * time.Hour
	unused := seedCacheFile(t, dir, binHash("1"), old)
	kept := seedCacheFile(t, dir, binHash("2"), old)
	fresh := seedCacheFile(t, dir, binHash("3"), time.Minute)
	staging := seedCacheFile(t, dir, ".download-123", old)
	upper := seedCacheFile(t, dir, strings.Repeat("A", 64), old)
	short := seedCacheFile(t, dir, "abc", old)
	subdir := filepath.Join(dir, binHash("4"))
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := seedCacheFile(t, t.TempDir(), "target", old)
	link := filepath.Join(dir, binHash("5"))
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	n, err := cleanBinaryCache(dir, map[string]bool{binHash("2"): true})
	if err != nil {
		t.Fatalf("cleanBinaryCache() = %v", err)
	}
	if n != 1 {
		t.Errorf("cleanBinaryCache() removed %d, want 1", n)
	}
	assertExists(t, unused, false)
	for _, p := range []string{kept, fresh, staging, upper, short, subdir, link, outside} {
		assertExists(t, p, true)
	}
}

func TestCleanBinaryCacheMissing(t *testing.T) {
	t.Parallel()
	n, err := cleanBinaryCache(filepath.Join(t.TempDir(), "binaries", "sha256"), nil)
	if err != nil || n != 0 {
		t.Errorf("cleanBinaryCache(missing) = %d, %v, want 0, nil", n, err)
	}
}

func TestCleanBinaryCacheSymlinkedDir(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	victim := seedCacheFile(t, filepath.Join(outside, "sha256"), binHash("1"), 48*time.Hour)

	// Both the sha256 directory and its parent are refused when linked.
	for name, build := range map[string]func(root string) string{
		"sha256 linked": func(root string) string {
			if err := os.MkdirAll(filepath.Join(root, "binaries"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "sha256"), filepath.Join(root, "binaries", "sha256")); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(root, "binaries", "sha256")
		},
		"binaries linked": func(root string) string {
			if err := os.Symlink(outside, filepath.Join(root, "binaries")); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(root, "binaries", "sha256")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := build(t.TempDir())
			if n, err := cleanBinaryCache(dir, nil); err == nil || n != 0 {
				t.Errorf("cleanBinaryCache(%s) = %d, %v, want 0 and an error", name, n, err)
			}
			assertExists(t, victim, true)
		})
	}
}

func TestSharedPartsBinaries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var found *diskPart
	for _, p := range sharedParts(root) {
		if p.Name == binariesPartName {
			found = &p
		}
	}
	if found == nil {
		t.Fatalf("sharedParts has no %q part", binariesPartName)
	}
	if found.Clean != cleanRuntime {
		t.Errorf("binaries part clean category = %q, want %q", found.Clean, cleanRuntime)
	}
	if len(found.paths) != 1 || found.paths[0] != filepath.Join(root, "binaries") {
		t.Errorf("binaries part paths = %v, want the binaries directory", found.paths)
	}
}

func TestDescribePartsBinaries(t *testing.T) {
	t.Parallel()
	got := describeParts([]diskPart{{Name: binariesPartName, Clean: cleanRuntime}})
	assertContains(t, got, "unused downloaded binaries")
}

func TestCleanSharedBinaries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := binaryCacheDir()
	old := 48 * time.Hour
	used := seedCacheFile(t, dir, binHash("a"), old)
	override := seedCacheFile(t, dir, binHash("b"), old)
	unused := seedCacheFile(t, dir, binHash("c"), old)
	cfg := &config.Config{
		Defaults: config.Defaults{Binaries: []config.Binary{{URL: "https://example.com/a", Hash: "sha256:" + binHash("a")}}},
		Workspaces: map[string]config.Workspace{
			"w": {Binaries: []config.Binary{{URL: "https://example.com/b", Hash: "sha256:" + binHash("b")}}},
		},
	}
	parts := []diskPart{{Name: binariesPartName, Clean: cleanRuntime, paths: []string{filepath.Join(vmRootDir(), "binaries")}}}
	if err := cleanShared(cfg, parts); err != nil {
		t.Fatalf("cleanShared() = %v", err)
	}
	assertExists(t, used, true)
	assertExists(t, override, true)
	assertExists(t, unused, false)
}
