//go:build !darwin && !linux

package cmd

import (
	"context"
	"errors"
	"io"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/workspace"
	"github.com/spf13/cobra"
)

var errVMUnsupported = errors.New(`backend "vm" is supported on macOS and Linux only`)

func runUpVM(context.Context, *config.Config, *workspace.Resolved) error { return errVMUnsupported }

func runSessionVM(context.Context, *config.Config, *workspace.Resolved, vmSessionOptions) error {
	return errVMUnsupported
}

func listSessionsVM(context.Context, *workspace.Resolved) error { return errVMUnsupported }

func stopSessionVM(context.Context, *workspace.Resolved, string) error { return errVMUnsupported }

func downVM(context.Context, *workspace.Resolved, bool) error { return errVMUnsupported }

func statusVM(context.Context, *workspace.Resolved) error { return errVMUnsupported }

func workspaceStatus(context.Context, *workspace.Resolved) (bool, int, int, error) {
	return false, 0, 0, errVMUnsupported
}

func logsVM(context.Context, *workspace.Resolved, bool, io.Writer) error { return errVMUnsupported }

func restartVMIfRunning(context.Context, *workspace.Resolved) error { return errVMUnsupported }

func reloadVM(context.Context, *config.Config, *workspace.Resolved, bool) error {
	return errVMUnsupported
}

func workspaceRunning(*workspace.Resolved) (bool, error) { return false, errVMUnsupported }

func trafficVM(context.Context, *workspace.Resolved, logView, bool, io.Writer) error {
	return errVMUnsupported
}

func execLogVM(context.Context, *workspace.Resolved, logView, bool, io.Writer) error {
	return errVMUnsupported
}

func execVM(*cobra.Command, *workspace.Resolved, []string) error { return errVMUnsupported }

func execDetachedVM(*cobra.Command, *workspace.Resolved, []string) error { return errVMUnsupported }

func authVM(*cobra.Command, *workspace.Resolved, authOptions) error { return errVMUnsupported }

func duVM(context.Context, *config.Config, string, bool, io.Writer) error { return errVMUnsupported }

func cleanVM(context.Context, *config.Config, string, cleanOptions) error { return errVMUnsupported }
