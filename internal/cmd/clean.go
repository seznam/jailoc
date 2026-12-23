package cmd

import (
	"errors"
	"fmt"
	"os"

	"github.com/seznam/jailoc/internal/config"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Categories of `jailoc clean`, which are also its flags.
const (
	cleanCache      = "cache"
	cleanDocker     = "docker"
	cleanTmp        = "tmp"
	cleanBuilder    = "builder"
	cleanLogs       = "logs"
	cleanLegacyHome = "legacy-home"
	cleanImages     = "images"
	cleanRuntime    = "runtime"
)

// cleanCategories are the categories of `jailoc clean` with their flag usage.
var cleanCategories = []struct{ name, usage string }{
	{cleanCache, "delete the cache disk (~/.cache: Go modules, npm, pip and other caches)"},
	{cleanDocker, "delete the Docker data disk of enable_docker workspaces"},
	{cleanTmp, "delete a /tmp disk left behind by a stopped workspace"},
	{cleanBuilder, "delete the Docker disk of the image builder VMs (build cache)"},
	{cleanLogs, "delete VM, console, supervisor, up and traffic logs"},
	{cleanLegacyHome, "delete home directories archived by earlier jailoc versions"},
	{cleanImages, "delete images and layers no workspace uses from the VM image cache"},
	{cleanRuntime, "delete VM runtimes, guest binaries and downloaded binaries no workspace uses"},
}

// cleanOptions selects what `jailoc clean` deletes.
type cleanOptions struct {
	categories map[string]bool
	orphans    bool
	yes        bool
}

var (
	cleanSelected = map[string]*bool{}
	cleanOrphans  bool
	cleanYes      bool
)

var cleanCmd = &cobra.Command{
	Use:   "clean [workspace]",
	Short: "Free disk space taken by workspace caches, logs and unused images",
	Long: `Delete what jailoc recreates on demand: the cache disk, the Docker data disk,
builder disks, logs, archived home directories and unused entries of the shared
image, runtime and downloaded binary caches. Every category is on by default;
turn one off with --<category>=false, for example --docker=false. Agent state
(state.img: agent sessions, settings and credentials) is never deleted.

A running workspace is not cleaned: stop it with jailoc down, clean it, and start
it again with jailoc up. A builder VM that is building is skipped.

Without a workspace argument or --workspace, clean covers every workspace that
has VM state and the caches the workspaces share. --orphans also deletes the
whole VM state, agent state included, of workspaces no longer in the
configuration.`,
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
		if err := checkSharedFlags(name, cmd.Flags().Changed, cleanSelected); err != nil {
			return err
		}
		interactive := term.IsTerminal(int(os.Stdin.Fd())) //nolint:gosec // G115: file descriptors fit in int
		if !interactive && !cleanYes && !isAccessibleEnv() {
			return errors.New("clean asks for confirmation; run it in a terminal or pass --yes")
		}
		opts := cleanOptions{categories: map[string]bool{}, orphans: cleanOrphans, yes: cleanYes}
		for c, on := range cleanSelected {
			opts.categories[c] = *on
		}
		return cleanVM(cmd.Context(), cfg, name, opts)
	},
}

// checkSharedFlags rejects --images and --runtime turned on explicitly for the
// workspace name: the shared caches are cleaned only without a workspace.
func checkSharedFlags(name string, changed func(string) bool, selected map[string]*bool) error {
	if name == "" {
		return nil
	}
	for _, c := range []string{cleanImages, cleanRuntime} {
		if changed(c) && *selected[c] {
			return fmt.Errorf("--%s cleans a cache all workspaces share; run jailoc clean without a workspace", c)
		}
	}
	return nil
}

func init() {
	for _, c := range cleanCategories {
		cleanSelected[c.name] = cleanCmd.Flags().Bool(c.name, true, c.usage)
	}
	cleanCmd.Flags().BoolVar(&cleanOrphans, "orphans", false, "delete the whole VM state, agent state included, of workspaces not in the configuration")
	cleanCmd.Flags().BoolVarP(&cleanYes, "yes", "y", false, "do not ask for confirmation")
	rootCmd.AddCommand(cleanCmd)
}
