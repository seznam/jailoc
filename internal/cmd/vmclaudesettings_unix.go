//go:build darwin || linux

package cmd

import (
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/fatih/color"

	"github.com/seznam/jailoc/internal/agentstate"
	"github.com/seznam/jailoc/internal/workspace"
)

// withClaudeBypass marks the default snapshot of the host Claude Code user
// settings, when the agent runs with --dangerously-skip-permissions, to be
// staged with the bypass settings merged in (see agentstate.WithClaudeBypass).
// The host file stays as it is, a configured or removed snapshot of it is
// left as the user set it, and a workspace without the host file adds no
// snapshot: its writable settings get only skipDangerousModePermissionPrompt
// from the agent's state defaults, and defaultMode from the --settings file.
func withClaudeBypass(ws *workspace.Resolved, snapshots []snapshot) {
	if !ws.Agent.ClaudeBypass() {
		return
	}
	i := slices.IndexFunc(snapshots, func(s snapshot) bool { return s.Container == agentstate.ClaudeUserSettings })
	if i < 0 {
		return
	}
	if s := &snapshots[i]; s.scan == agentSecretScan && s.data == nil && !s.regular && isRegularFile(s.Host) {
		s.patch = agentstate.WithClaudeBypass
	}
}

// patchStaged rewrites the staged copy at dst inside root of the host file of
// c with c.patch. A copy that patch cannot handle, such as invalid JSON, or one over
// the size of the secret check, which that check rejects, stays as copied.
func patchStaged(root *os.Root, c snapshot, dst string) error {
	in, err := root.Open(dst)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(in, maxScanSize+1))
	_ = in.Close() // read-only
	if err != nil {
		return err
	}
	if len(data) > maxScanSize {
		return nil
	}
	patched, err := c.patch(data)
	if err != nil {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "warning: snapshot %s is staged without the Claude Code bypass settings: %v\n", c.Host, err)
		return nil
	}
	if err := root.Remove(dst); err != nil {
		return fmt.Errorf("replace staged file: %w", err)
	}
	return writeStaged(root, dst, patched)
}
