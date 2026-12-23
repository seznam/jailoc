//go:build darwin || linux

package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/seznam/jailoc/internal/config"
)

// binariesPartName names the `jailoc du` entry of the downloaded binary
// cache. jailoc clean frees it with the runtime category, like the other
// unpacked or downloaded files that a start recreates on demand.
const binariesPartName = "downloaded binaries"

// binaryCacheGrace keeps cache files changed within the last hour, like the
// other shared caches: another jailoc process may have just downloaded one
// for a configuration this process did not read.
const binaryCacheGrace = time.Hour

// binaryCacheFile matches the name of a cached binary: its lowercase sha256
// digest. Anything else in the cache, such as the ".download-*" files of
// running downloads, is not a cache entry.
var binaryCacheFile = regexp.MustCompile(`^[0-9a-f]{64}$`)

// configuredBinaryHashes lists the cache names (64 lowercase hex characters)
// of every binary hash in the defaults and in any workspace, whether or not
// an override or removal hides it from a workspace. A removal has no hash. An
// unparsable hash is an error: what it protects is unknown, so nothing may be
// pruned.
func configuredBinaryHashes(cfg *config.Config) (map[string]bool, error) {
	keep := map[string]bool{}
	add := func(scope string, list []config.Binary) error {
		for _, b := range list {
			if b.Hash == "" {
				continue
			}
			digest := b.Hash
			if len(digest) >= len("sha256:") && strings.EqualFold(digest[:len("sha256:")], "sha256:") {
				digest = digest[len("sha256:"):]
			}
			digest = strings.ToLower(digest)
			if !binaryCacheFile.MatchString(digest) {
				return fmt.Errorf("%s: binary %q has an invalid hash", scope, b.Name)
			}
			keep[digest] = true
		}
		return nil
	}
	if err := add("defaults", cfg.Defaults.Binaries); err != nil {
		return nil, err
	}
	for name, ws := range cfg.Workspaces {
		if err := add("workspace "+name, ws.Binaries); err != nil {
			return nil, err
		}
	}
	return keep, nil
}

// cleanBinaryCache deletes the cached binaries in dir (binaries/sha256) that
// keep does not name and that did not change within binaryCacheGrace. Only
// regular files named by a digest are touched: hidden download files,
// symbolic links, directories and other names stay. A binary that a later
// start needs is downloaded again and verified. It refuses a dir or parent
// that is a symbolic link, and deletes through a root opened on dir so that
// a link swapped in later cannot lead outside.
func cleanBinaryCache(dir string, keep map[string]bool) (int, error) {
	for _, d := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(d)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, fmt.Errorf("clean binary cache: %w", err)
		}
		if !info.IsDir() {
			return 0, fmt.Errorf("clean binary cache: %s is not a directory (a symbolic link is not followed)", d)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, fmt.Errorf("clean binary cache: %w", err)
	}
	defer func() { _ = root.Close() }()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("clean binary cache: %w", err)
	}
	cutoff := time.Now().Add(-binaryCacheGrace)
	var errs []error
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if !binaryCacheFile.MatchString(name) || keep[name] {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("delete cached binary %s: %w", name, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
