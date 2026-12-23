//go:build vmintegration

package vmintegration

// TestBinaries checks the workspace `binaries` setting end to end: a binary is
// installed at /usr/local/bin/<name> as a read-only executable, a reload
// replaces it, a reload that cannot stage the new one leaves the old one in
// place, and dropping it from the configuration removes it.
//
// No download happens: the binaries are tiny shell scripts written into the
// host cache of verified downloads before the VM boots, so the https://
// example.invalid URL is never contacted. The failed reload relies on the same
// cache: a cached plain script has no archive to extract the configured path
// from. The test reuses TestMain, the helpers and the workspace name of
// vm_test.go and tmp_test.go and is not parallel. Run only this one with:
//
//	go test -tags vmintegration -v -timeout 45m -run 'TestBinaries' ./internal/vmintegration/

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	binaryName      = "mytool"
	guestBinaryPath = "/usr/local/bin/" + binaryName
	binaryURL       = "https://example.invalid/tool"
)

// binaryCacheDir is the host cache of downloaded binaries in the test home,
// one file per sha256 digest (vmRootDir()/binaries/sha256).
func binaryCacheDir() string {
	return filepath.Join(home, ".cache", "jailoc-vm", "binaries", "sha256")
}

// seedBinary stores content in the host binary cache and returns its
// "sha256:<hex>" digest for the configuration.
func seedBinary(t *testing.T, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	if err := os.MkdirAll(binaryCacheDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(binaryCacheDir(), digest)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil { //nolint:gosec // G703: test directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	return "sha256:" + digest
}

// binarySettings is the workspace setting that installs one binary named
// binaryName; extract is left out when empty.
func binarySettings(hash, extract string) string {
	extractField := ""
	if extract != "" {
		extractField = fmt.Sprintf(", extract = %q", extract)
	}
	return fmt.Sprintf("binaries = [{url = %q, hash = %q, name = %q%s}]", binaryURL, hash, binaryName, extractField)
}

// binaryScript is an executable that prints its version.
func binaryScript(version string) string {
	return "#!/bin/sh\necho " + version + "\n"
}

// checkBinary runs the installed binary and checks that nothing in the guest,
// root included, can write to it.
func checkBinary(ctx context.Context, t *testing.T, wantOutput string) {
	t.Helper()
	if got := mustGuest(ctx, t, guestBinaryPath); got != wantOutput {
		t.Fatalf("%s printed %q, want %q", guestBinaryPath, got, wantOutput)
	}
	if got := mustGuest(ctx, t, "stat -c %a "+guestBinaryPath); got != "555" {
		t.Fatalf("mode of %s = %q, want 555", guestBinaryPath, got)
	}
	for _, prefix := range []string{"", "sudo -n "} {
		if out, err := guest(ctx, t, prefix+"sh -c ': >> "+guestBinaryPath+"'"); err == nil {
			t.Fatalf("%swrite to %s succeeded: %s", prefix, guestBinaryPath, out)
		}
	}
}

func TestBinaries(t *testing.T) {
	v1 := seedBinary(t, binaryScript("mytool-v1"))
	v2 := seedBinary(t, binaryScript("mytool-v2"))
	// A plain script is not an archive, so a configuration that extracts a
	// file from it fails when the binary is staged.
	notArchive := seedBinary(t, binaryScript("mytool-not-an-archive"))

	ctx := startTmpWorkspace(t, tmpWorkspace{Settings: binarySettings(v1, "")}, 20*time.Minute)

	t.Run("installed as a read-only executable", func(t *testing.T) {
		checkBinary(ctx, t, "mytool-v1")
	})

	t.Run("reload replaces the binary", func(t *testing.T) {
		writeTmpConfig(t, tmpWorkspace{Settings: binarySettings(v2, "")})
		if out := jailoc(ctx, t, "", "reload", workspaceName); strings.Contains(out, "jailoc restart") {
			t.Fatalf("reload asks for a restart:\n%s", out)
		}
		checkBinary(ctx, t, "mytool-v2")
	})

	t.Run("failed reload keeps the old binary", func(t *testing.T) {
		writeTmpConfig(t, tmpWorkspace{Settings: binarySettings(notArchive, "bin/mytool")})
		out, err := tmpJailoc(ctx, "reload", workspaceName)
		if err == nil {
			t.Fatalf("reload with an extract from a plain file succeeded:\n%s", out)
		}
		for _, want := range []string{"binary " + binaryName, "unrecognized archive"} {
			if !strings.Contains(out, want) {
				t.Fatalf("reload error misses %q:\n%s", want, tail([]byte(out), 2000))
			}
		}
		checkBinary(ctx, t, "mytool-v2")
	})

	t.Run("reload removes the binary", func(t *testing.T) {
		writeTmpConfig(t, tmpWorkspace{})
		if out := jailoc(ctx, t, "", "reload", workspaceName); strings.Contains(out, "jailoc restart") {
			t.Fatalf("reload asks for a restart:\n%s", out)
		}
		if out, err := guest(ctx, t, "test -e "+guestBinaryPath); err == nil {
			t.Fatalf("removed binary still present: %s", out)
		}
	})
}
