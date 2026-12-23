//go:build darwin || linux

package cmd

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"github.com/seznam/jailoc/internal/binary"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/workspace"
)

// guestBinDir is the guest directory that holds the workspace binaries.
const guestBinDir = "/usr/local/bin"

// binaryMode is the mode of a staged binary: executable, never writable.
const binaryMode os.FileMode = 0o555

// binaryCacheDir is the host cache of downloaded binaries, one file per
// sha256 digest.
func binaryCacheDir() string {
	return filepath.Join(vmRootDir(), "binaries", "sha256")
}

// binarySnapshots returns the workspace binaries as snapshots at
// guestBinDir/<name>. Their content is fetched when they are staged
// (see stageBinary), so a download failure fails stageSnapshots before it
// publishes anything. checkSnapshots rejects destinations that clash with
// other snapshots or shares.
func binarySnapshots(ws *workspace.Resolved) []snapshot {
	out := make([]snapshot, 0, len(ws.Binaries))
	for _, b := range ws.Binaries {
		out = append(out, snapshot{Mount: mountOf("", path.Join(guestBinDir, b.Name)), binary: &b})
	}
	return out
}

// label names the snapshot in errors: the host source, or the binary, which
// has none.
func (s snapshot) label() string {
	if s.binary != nil {
		return "binary " + s.binary.Name
	}
	return s.Host
}

// stageBinary writes the binary b, taken from the verified cache or
// downloaded into it, to the new file dst inside root as a read-only
// executable. Errors never contain the URL, which may carry credentials.
func stageBinary(ctx context.Context, root *os.Root, b config.Binary, dst string) error {
	src, err := binary.Open(ctx, binaryCacheDir(), b.URL, b.Hash)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	defer func() { _ = src.Close() }()
	out, err := root.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, binaryMode)
	if err != nil {
		return fmt.Errorf("create staged binary: %w", err)
	}
	if err := binary.Copy(out, src, b.Extract); err != nil {
		_ = out.Close()
		return fmt.Errorf("write staged binary: %w", err)
	}
	// The umask may have cleared bits of the creation mode.
	if err := out.Chmod(binaryMode); err != nil {
		_ = out.Close()
		return fmt.Errorf("set staged binary mode: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close staged binary: %w", err)
	}
	return nil
}
