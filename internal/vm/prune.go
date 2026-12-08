package vm

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/stacklok/go-microvm/image"
)

// Image cache pruning keeps entries younger than pruneGrace: another jailoc
// process may have unpacked an image it has not recorded in a spec yet, and a
// VM supervisor may be pulling its base image right now.
const (
	pruneGrace         = time.Hour
	runtimeUnusedLimit = 7 * 24 * time.Hour
	layerUnusedLimit   = 14 * 24 * time.Hour
)

// PruneResult reports what PruneImages removed.
type PruneResult struct {
	Refs, Images, Layers int
}

// PruneImages drops workspace images from the image cache at cacheDir that
// no reference in keep names, together with the EROFS layers no remaining
// workspace image uses. In go-microvm's part of the cache, which holds the
// builder image and workspace images of older releases, it drops the
// unpacked images no reference points to any more, with the composed-layer
// snapshots none of the remaining images starts with, and extracted layers
// unused for two weeks. Only workspace image references (RootFSRef and the
// older unpacked ones) are dropped; other references such as the builder
// image stay. Entries changed within the last hour are kept.
func PruneImages(cacheDir string, keep []string) (PruneResult, error) {
	return pruneImages(cacheDir, keep, layerUnusedLimit)
}

// CleanImages is PruneImages for `jailoc clean`: extracted layers go once no
// image uses them, after the same one-hour grace as everything else.
func CleanImages(cacheDir string, keep []string) (PruneResult, error) {
	return pruneImages(cacheDir, keep, pruneGrace)
}

func pruneImages(cacheDir string, keep []string, layerUnused time.Duration) (PruneResult, error) {
	var res PruneResult
	unlock, err := lockCache(cacheDir)
	if err != nil {
		return res, err
	}
	defer unlock()

	kept := make(map[string]bool, len(keep))
	for _, ref := range keep {
		kept[ref] = true
	}
	cutoff := time.Now().Add(-pruneGrace)
	old := func(path string) bool {
		info, err := os.Lstat(path)
		return err == nil && info.ModTime().Before(cutoff)
	}

	if err := pruneEROFS(cacheDir, kept, old, &res); err != nil {
		return res, err
	}

	refsDir := filepath.Join(cacheDir, "refs")
	entries, err := os.ReadDir(refsDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return res, fmt.Errorf("read image cache references: %w", err)
	}
	live := map[string]bool{}
	for _, e := range entries {
		path := filepath.Join(refsDir, e.Name())
		data, err := os.ReadFile(path) //nolint:gosec // G304: file inside jailoc's image cache
		if err != nil || e.IsDir() {
			continue
		}
		ref, digest := parseRef(data)
		if strings.HasPrefix(ref, legacyRootfsRepo+":") && !kept[ref] && old(path) {
			if err := os.Remove(path); err != nil {
				return res, fmt.Errorf("remove image reference %s: %w", ref, err)
			}
			res.Refs++
			continue
		}
		if digest != "" {
			live[digest] = true
		}
	}

	dirs, err := os.ReadDir(cacheDir)
	if err != nil {
		return res, fmt.Errorf("read image cache: %w", err)
	}
	for _, e := range dirs {
		name := e.Name()
		path := filepath.Join(cacheDir, name)
		if !e.IsDir() || !strings.HasPrefix(name, "sha256-") || live[strings.Replace(name, "-", ":", 1)] || !old(path) {
			continue
		}
		if err := RemoveTree(path); err != nil {
			return res, fmt.Errorf("remove unpacked image %s: %w", name, err)
		}
		res.Images++
	}

	if _, err := image.NewCache(cacheDir).PruneSnapshots(pruneGrace); err != nil {
		return res, fmt.Errorf("remove unused image snapshots: %w", err)
	}

	// Pruning must not migrate the cache format, so the layers are evicted
	// without their parent cache.
	n, err := image.NewLayerCache(filepath.Join(cacheDir, "layers")).Evict(layerUnused)
	res.Layers += n
	if err != nil {
		return res, fmt.Errorf("remove unused image layers: %w", err)
	}
	return res, nil
}

// pruneEROFS removes the EROFS workspace images whose reference is not in
// kept and the layer images no workspace image links to, along with staging
// files of interrupted imports.
func pruneEROFS(cacheDir string, kept map[string]bool, old func(string) bool, res *PruneResult) error {
	images := filepath.Join(cacheDir, erofsDir, imagesDir)
	entries, err := os.ReadDir(images)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read workspace images: %w", err)
	}
	for _, e := range entries {
		path := filepath.Join(images, e.Name())
		staging := strings.HasPrefix(e.Name(), ".")
		if !old(path) || !staging && kept[rootfsRepo+":"+e.Name()] {
			continue
		}
		if err := RemoveTree(path); err != nil {
			return fmt.Errorf("remove workspace image %s: %w", e.Name(), err)
		}
		if !staging {
			res.Images++
		}
	}

	layers := filepath.Join(cacheDir, erofsDir, layersDir)
	entries, err = os.ReadDir(layers)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read image layers: %w", err)
	}
	for _, e := range entries {
		path := filepath.Join(layers, e.Name())
		info, err := e.Info()
		if err != nil || !old(path) {
			continue
		}
		// Every workspace image holds a hard link to each of its layers.
		staging := strings.HasPrefix(e.Name(), ".")
		if st, ok := info.Sys().(*syscall.Stat_t); !staging && (!ok || st.Nlink > 1) {
			continue
		}
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove image layer %s: %w", e.Name(), err)
		}
		if !staging {
			res.Layers++
		}
	}
	return nil
}

// PruneCacheDirs removes subdirectories of cacheDir (such as unpacked VM
// runtimes or extracted guest binaries) that no path in keepPaths lies under
// and that have not been used for seven days. Hidden staging directories are
// ignored.
func PruneCacheDirs(cacheDir string, keepPaths []string) (int, error) {
	return pruneCacheDirs(cacheDir, keepPaths, runtimeUnusedLimit)
}

// CleanCacheDirs is PruneCacheDirs for `jailoc clean`: it removes the
// unreferenced entries unused for an hour, not a week.
func CleanCacheDirs(cacheDir string, keepPaths []string) (int, error) {
	return pruneCacheDirs(cacheDir, keepPaths, pruneGrace)
}

func pruneCacheDirs(cacheDir string, keepPaths []string, unused time.Duration) (int, error) {
	unlock, err := lockDir(cacheDir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer unlock()

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return 0, fmt.Errorf("read cache directory %s: %w", cacheDir, err)
	}
	// A kept path may reach an entry through a symbolic link, and the cache
	// directory itself may sit behind one: compare real paths too.
	realCacheDir, err := filepath.EvalSymlinks(cacheDir)
	if err != nil {
		return 0, fmt.Errorf("resolve cache directory %s: %w", cacheDir, err)
	}
	keep, err := withRealPaths(keepPaths)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-unused)
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		dir := filepath.Join(cacheDir, name)
		if pathWithinAny(dir, keep) || pathWithinAny(filepath.Join(realCacheDir, name), keep) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := RemoveTree(dir); err != nil {
			return removed, fmt.Errorf("remove unused cache entry %s: %w", name, err)
		}
		removed++
	}
	return removed, nil
}

// withRealPaths returns paths followed by the real path of each that exists.
func withRealPaths(paths []string) ([]string, error) {
	out := slices.Clone(paths)
	for _, p := range paths {
		if p == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve kept path %s: %w", p, err)
		}
		out = append(out, resolved)
	}
	return out, nil
}

func pathWithinAny(dir string, paths []string) bool {
	cleanDir := filepath.Clean(dir)
	prefix := cleanDir + string(filepath.Separator)
	for _, p := range paths {
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if clean == cleanDir || strings.HasPrefix(clean, prefix) {
			return true
		}
	}
	return false
}

// parseRef reads an image cache reference file: "ref\tdigest", or a bare
// digest in older caches.
func parseRef(data []byte) (ref, digest string) {
	content := strings.TrimSpace(string(data))
	if before, after, ok := strings.Cut(content, "\t"); ok {
		return before, after
	}
	return "", content
}

// RemoveTree deletes path, first making directories writable: unpacked
// images keep read-only directories from the image, and the guest can leave
// directories without permissions in its data directory.
func RemoveTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) //nolint:gosec // G302: owner-only, directory is about to be removed
		}
		return nil
	})
	return os.RemoveAll(path)
}

// lockCache serializes image cache imports and pruning between jailoc
// processes.
func lockCache(cacheDir string) (func(), error) {
	if err := privateCacheDir(cacheDir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(cacheDir, ".jailoc.lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: lock file inside jailoc's image cache
	if err != nil {
		return nil, fmt.Errorf("open image cache lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: file descriptors fit in int
		_ = f.Close()
		return nil, fmt.Errorf("lock image cache: %w", err)
	}
	return func() { _ = f.Close() }, nil
}

// lockDir acquires an exclusive flock on dir itself so callers serialize
// without creating lock files inside dir.
func lockDir(dir string) (func(), error) {
	f, err := os.Open(dir) //nolint:gosec // G304: jailoc-owned cache directory
	if err != nil {
		return nil, fmt.Errorf("open cache directory %s: %w", dir, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // G115: file descriptors fit in int
		_ = f.Close()
		return nil, fmt.Errorf("lock cache directory %s: %w", dir, err)
	}
	return func() { _ = f.Close() }, nil
}

// privateCacheDir creates the image cache with mode 0700, or restricts an
// existing one. On Linux hosts go-microvm keeps setuid and setgid bits in
// cached rootfs trees and only uses a cache no other user can reach.
func privateCacheDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create image cache: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs its search bit
		return fmt.Errorf("make image cache private: %w", err)
	}
	return nil
}
