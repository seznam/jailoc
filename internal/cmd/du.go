package cmd

import (
	"fmt"
	"os"

	"github.com/seznam/jailoc/internal/config"
	"github.com/spf13/cobra"
)

var duJSON bool

var duCmd = &cobra.Command{
	Use:   "du [workspace]",
	Short: "Show what takes disk space in jailoc's VM directories",
	Long: `Show the host disk space used by every workspace VM and by the caches
the workspaces share, largest first. Sizes are allocated blocks: the sparse disk
images of a workspace take only what the guest has written to them. The CLEAN
column names the jailoc clean category that frees an entry; agent state is never
cleaned. For a running workspace, du also asks its guest what fills the cache
disk, /tmp and the Docker disk.

Without a workspace argument or --workspace, du lists every workspace that has
VM state, including workspaces no longer in the configuration.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		name, err := diskTarget(args)
		if err != nil {
			return err
		}
		return duVM(cmd.Context(), cfg, name, duJSON, os.Stdout)
	},
}

// diskTarget is the workspace that du and clean are limited to: the argument
// or an explicit --workspace, else "" for all workspaces with VM state. The
// workspace need not be configured any more, so its name is only validated.
func diskTarget(args []string) (string, error) {
	name := ""
	switch {
	case len(args) > 0:
		name = args[0]
	case workspaceExplicit:
		name = workspaceFlag
	default:
		return "", nil
	}
	if err := config.ValidateWorkspaceName(name); err != nil {
		return "", err
	}
	return name, nil
}

func init() {
	duCmd.Flags().BoolVar(&duJSON, "json", false, "print the report as JSON")
	rootCmd.AddCommand(duCmd)
}
