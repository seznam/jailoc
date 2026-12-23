//go:build darwin || linux

package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

// seedBinary stores content in the binary cache under HOME, as an earlier
// download would have, and returns its sha256 hash. Staging then needs no
// network.
func seedBinary(t *testing.T, content []byte) string {
	t.Helper()
	sum := sha256.Sum256(content)
	name := hex.EncodeToString(sum[:])
	dir := filepath.Join(vmRootDir(), "binaries", "sha256")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return "sha256:" + name
}

func tarGzMember(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestVMSnapshotsBinaries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	ws := &workspace.Resolved{Name: "w", Binaries: []config.Binary{
		{Name: "tool", URL: "https://example.invalid/tool", Hash: "sha256:" + strings.Repeat("a", 64)},
		{Name: "other", URL: "https://example.invalid/other.tgz", Hash: "sha256:" + strings.Repeat("b", 64), Extract: "pkg/other"},
	}}
	got, err := vmSnapshots(ws, nil)
	if err != nil {
		t.Fatalf("vmSnapshots: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("snapshots = %v, want one per binary", got)
	}
	for i, s := range got {
		b := ws.Binaries[i]
		if s.Container != guestBinDir+"/"+b.Name || s.binary == nil || *s.binary != b {
			t.Errorf("snapshot %d = %+v, want binary %v at %s/%s", i, s, b, guestBinDir, b.Name)
		}
	}
}

func TestCheckSnapshotsBinaries(t *testing.T) {
	t.Parallel()
	ws := &workspace.Resolved{Name: "w"}
	bin := func(name string) snapshot {
		return snapshot{Mount: mountOf("", guestBinDir+"/"+name), binary: &config.Binary{Name: name}}
	}
	tests := []struct {
		name      string
		snapshots []snapshot
		shares    []vm.Share
		wantError string
	}{
		{name: "binaries", snapshots: []snapshot{bin("a"), bin("b")}},
		{name: "duplicate name", snapshots: []snapshot{bin("a"), bin("a")}, wantError: "overlaps"},
		{name: "inside a directory snapshot", snapshots: []snapshot{{Mount: mountOf("/h/bin", guestBinDir)}, bin("a")}, wantError: "overlaps"},
		{name: "replaced by a snapshot", snapshots: []snapshot{bin("a"), {Mount: mountOf("/h/a", guestBinDir+"/a")}}, wantError: "overlaps"},
		{name: "share over the destination", snapshots: []snapshot{bin("a")}, shares: []vm.Share{{HostPath: "/h/bin", GuestPath: guestBinDir}}, wantError: "overlaps the shared path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkSnapshots(ws, tt.snapshots, tt.shares)
			if tt.wantError == "" && err != nil {
				t.Fatalf("checkSnapshots: %v", err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("checkSnapshots error = %v, want %q", err, tt.wantError)
			}
		})
	}
}

func TestStageSnapshotsBinaries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	raw := []byte("#!/bin/sh\necho raw\n")
	inner := []byte("#!/bin/sh\necho extracted\n")
	rawHash := seedBinary(t, raw)
	archive := tarGzMember(t, "pkg/tool2", inner)
	archiveHash := seedBinary(t, archive)
	snapshots := []snapshot{
		{Mount: mountOf("", guestBinDir+"/tool"), binary: &config.Binary{Name: "tool", URL: "https://example.invalid/tool", Hash: rawHash}},
		{Mount: mountOf("", guestBinDir+"/tool2"), binary: &config.Binary{Name: "tool2", URL: "https://example.invalid/tool2.tgz", Hash: archiveHash, Extract: "pkg/tool2"}},
	}
	state := t.TempDir()

	binds, err := stageSnapshots(t.Context(), &workspace.Resolved{Name: "w"}, state, snapshots, "")
	if err != nil {
		t.Fatalf("stageSnapshots: %v", err)
	}
	gen := snapshotGeneration(binds)
	want := []guest.Snapshot{
		{Source: guest.SnapshotsDir + "/" + gen + "/0", Target: "/usr/local/bin/tool"},
		{Source: guest.SnapshotsDir + "/" + gen + "/1", Target: "/usr/local/bin/tool2"},
	}
	if gen == "" || !slices.Equal(binds, want) {
		t.Fatalf("binds = %v, want %v", binds, want)
	}
	genDir := filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, gen)
	for i, content := range [][]byte{raw, inner} {
		p := filepath.Join(genDir, string(rune('0'+i)))
		got, err := os.ReadFile(p) //nolint:gosec // G304: test file
		if err != nil || !bytes.Equal(got, content) {
			t.Errorf("staged binary %d = %q, %v; want %q", i, got, err, content)
		}
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o555 {
			t.Errorf("staged binary %d mode = %v, %v; want 0555", i, info, err)
		}
	}
	if _, err := os.Stat(filepath.Join(state, snapshotsStagingDir)); !os.IsNotExist(err) {
		t.Errorf("staging directory survived: %v", err)
	}
}

// A binary that cannot be fetched fails the staging before anything is
// published, and the generation the running guest binds stays.
func TestStageSnapshotsBinaryFailureKeepsLiveGeneration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	file := filepath.Join(t.TempDir(), "npmrc")
	if err := os.WriteFile(file, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := &workspace.Resolved{Name: "w"}
	state := t.TempDir()
	live, err := stageSnapshots(t.Context(), ws, state, []snapshot{{Mount: mountOf(file, "/home/agent/.npmrc")}}, "")
	if err != nil {
		t.Fatalf("stageSnapshots live: %v", err)
	}
	gen := snapshotGeneration(live)

	cached := seedBinary(t, []byte("cached"))
	_, err = stageSnapshots(t.Context(), ws, state, []snapshot{
		{Mount: mountOf(file, "/home/agent/.npmrc")},
		{Mount: mountOf("", guestBinDir+"/a"), binary: &config.Binary{Name: "a", URL: "https://example.invalid/a", Hash: cached}},
		// Not cached, and plain HTTP is refused, so no network is needed to fail.
		{Mount: mountOf("", guestBinDir+"/b"), binary: &config.Binary{Name: "b", URL: "http://example.invalid/b", Hash: "sha256:" + strings.Repeat("c", 64)}},
	}, gen)
	if err == nil {
		t.Fatal("stageSnapshots with an unfetchable binary: want error")
	}
	published, err := os.ReadDir(filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(published) != 1 || published[0].Name() != gen {
		t.Fatalf("published generations = %v, want only the live %q", published, gen)
	}
	if got, _ := os.ReadFile(filepath.Join(vm.GuestReadOnlyDir(state), snapshotsDir, gen, "0")); string(got) != "token" { //nolint:gosec // G304: test file
		t.Fatalf("live snapshot = %q, want token", got)
	}
	if _, err := os.Stat(filepath.Join(state, snapshotsStagingDir)); !os.IsNotExist(err) {
		t.Fatalf("staging directory survived: %v", err)
	}
}
