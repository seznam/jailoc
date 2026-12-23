//go:build darwin || linux

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/fatih/color"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guestbin"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

// errBuilderBusy reports a builder VM that builds or starts, which clean
// skips.
var errBuilderBusy = errors.New("a build is in progress")

// cleanPlan is what clean deletes from one workspace state directory: the
// parts, or with purge the whole directory.
type cleanPlan struct {
	d     workspaceDisk
	parts []diskPart
	purge bool
}

// cleanHint tells how to clean the running workspace name.
func cleanHint(name string) string {
	return fmt.Sprintf("stop it, clean it and start it again: jailoc down %[1]s && jailoc clean %[1]s && jailoc up %[1]s", name)
}

// cleanable returns the parts that opts selects and that take space.
func cleanable(parts []diskPart, opts cleanOptions) []diskPart {
	var out []diskPart
	for _, p := range parts {
		if p.Clean != "" && opts.categories[p.Clean] && (p.Allocated > 0 || p.Apparent > 0) {
			out = append(out, p)
		}
	}
	return out
}

// describeParts lists parts with their sizes for the confirmation.
func describeParts(parts []diskPart) string {
	s := make([]string, 0, len(parts))
	for _, p := range parts {
		switch p.Clean {
		case cleanImages:
			// The size is the whole cache: what is unused is known only when cleaning.
			s = append(s, fmt.Sprintf("unused images and layers (image cache: %s)", formatBytes(p.Allocated)))
		case cleanRuntime:
			if p.Name == binariesPartName {
				s = append(s, fmt.Sprintf("unused downloaded binaries (binary cache: %s)", formatBytes(p.Allocated)))
			} else {
				s = append(s, fmt.Sprintf("unused VM runtimes (runtime cache: %s)", formatBytes(p.Allocated)))
			}
		default:
			s = append(s, fmt.Sprintf("%s (%s)", p.Name, formatBytes(p.Allocated)))
		}
	}
	return strings.Join(s, ", ")
}

// cleanVM deletes what opts selects from the VM state of workspace name or,
// when name is "", of all workspaces and from what they share. Running
// workspaces are refused: a named one fails, the others are skipped.
func cleanVM(ctx context.Context, cfg *config.Config, name string, opts cleanOptions) error {
	before, err := measureDisk(cfg, name)
	if err != nil {
		return err
	}
	aliases, err := aliasedStateDirs(cfg)
	if err != nil {
		return err
	}
	var plans []cleanPlan
	for _, d := range before.Workspaces {
		if other, ok := aliases[d.Name]; ok {
			msg := fmt.Sprintf("the VM state of workspace %s overlaps with that of workspace %s through a symbolic link", d.Name, other)
			if name != "" {
				return fmt.Errorf("%s; clean refuses both", msg)
			}
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: %s; both are skipped\n", msg)
			continue
		}
		if d.Running {
			if name != "" {
				return fmt.Errorf("workspace %q is running; %s", name, cleanHint(name))
			}
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: workspace %s is running and is skipped; %s\n", d.Name, cleanHint(d.Name))
			continue
		}
		p := cleanPlan{d: d, purge: !d.Configured && opts.orphans && !linkedOrphan(d)}
		if !p.purge {
			p.parts = cleanable(d.Parts, opts)
		}
		if p.purge || len(p.parts) > 0 {
			plans = append(plans, p)
		}
	}
	var shared []diskPart
	if before.Shared != nil {
		shared = cleanable(before.Shared.Parts, opts)
	}
	if len(plans) == 0 && len(shared) == 0 {
		fmt.Println("Nothing to clean.")
		return nil
	}
	printCleanPlan(plans, shared, opts.orphans)
	ok, err := newStdinPromptIO(opts.yes).confirm(ctx, "Delete these files?", "", true)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	var errs []error
	var freed vm.Usage
	for _, p := range plans {
		if err := cleanWorkspace(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("workspace %q: %w", p.d.Name, err))
		}
		after, err := vm.DiskUsage(p.d.stateDir)
		if err != nil {
			errs = append(errs, fmt.Errorf("workspace %q: %w", p.d.Name, err))
			continue
		}
		f := p.d.Sub(after)
		freed.Add(f)
		_, _ = color.New(color.FgGreen).Printf("Freed %s in workspace %s\n", formatBytes(f.Allocated), p.d.Name)
	}
	if len(shared) > 0 {
		if err := cleanShared(cfg, shared); err != nil {
			errs = append(errs, err)
		}
		after, err := measureShared()
		if err != nil {
			errs = append(errs, err)
		} else {
			f := before.Shared.Sub(after.Usage)
			freed.Add(f)
			_, _ = color.New(color.FgGreen).Printf("Freed %s in shared caches\n", formatBytes(f.Allocated))
		}
	}
	if len(plans)+min(len(shared), 1) > 1 {
		_, _ = color.New(color.FgGreen).Printf("Freed %s in total\n", formatBytes(freed.Allocated))
	}
	return errors.Join(errs...)
}

// printCleanPlan prints what clean is about to delete.
func printCleanPlan(plans []cleanPlan, shared []diskPart, orphans bool) {
	fmt.Println("jailoc clean deletes:")
	for _, p := range plans {
		switch {
		case p.purge:
			fmt.Printf("  %s: the whole VM state, agent state included (%s); the workspace is not configured\n", p.d.Name, formatBytes(p.d.Allocated))
		case !p.d.Configured && !orphans:
			fmt.Printf("  %s: %s; the workspace is not configured, --orphans deletes all of it\n", p.d.Name, describeParts(p.parts))
		default:
			fmt.Printf("  %s: %s\n", p.d.Name, describeParts(p.parts))
		}
	}
	if len(shared) > 0 {
		fmt.Printf("  shared: %s\n", describeParts(shared))
	}
}

// linkedOrphan reports, with a warning, an unconfigured workspace whose VM
// state directory is a symbolic link: --orphans would delete only the link
// and leave the disks behind it, so it keeps both.
func linkedOrphan(d workspaceDisk) bool {
	target, err := os.Readlink(d.stateDir)
	if err != nil {
		return false
	}
	_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: --orphans keeps the VM state of workspace %s: %s is a symbolic link to %s; delete the link and its target yourself\n", d.Name, d.stateDir, target)
	return true
}

// aliasedStateDirs maps each workspace whose VM state directory is, contains
// or lies in that of another workspace, through a symbolic link under the
// workspaces directory, to one such other workspace. Cleaning either would
// delete files the other uses, and their starts take different start locks,
// so clean leaves both alone.
func aliasedStateDirs(cfg *config.Config) (map[string]string, error) {
	names, err := workspaceStateNames(cfg, "")
	if err != nil {
		return nil, err
	}
	reals := make([]string, len(names))
	for i, name := range names {
		if reals[i], err = filepath.EvalSymlinks(vmStateDir(name)); err != nil {
			return nil, fmt.Errorf("resolve VM state of workspace %q: %w", name, err)
		}
	}
	aliases := map[string]string{}
	for i := range names {
		for j := i + 1; j < len(names); j++ {
			if pathWithin(reals[i], reals[j]) || pathWithin(reals[j], reals[i]) {
				aliases[names[i]] = names[j]
				aliases[names[j]] = names[i]
			}
		}
	}
	return aliases, nil
}

// cleanWorkspace deletes what p selects while holding the start lock of the
// workspace, so the VM cannot start meanwhile. Files of the isolated builder
// go only while it is idle; a busy builder is skipped with a warning.
func cleanWorkspace(ctx context.Context, p cleanPlan) error {
	release, err := lockPurge(p.d.stateDir, p.d.Name)
	if err != nil {
		return err
	}
	defer release()
	alive, err := vmAlive(p.d.stateDir)
	if err != nil {
		return err
	}
	if alive {
		return fmt.Errorf("the VM started meanwhile; %s", cleanHint(p.d.Name))
	}
	builder := isolatedBuilderDir(p.d.stateDir)
	if p.purge {
		if err := checkBuilderGone(builder, p.d.Name); err != nil {
			return err
		}
		// Like `jailoc down --purge`: drop what jailoc keeps about the
		// workspace outside its state directory.
		purgeErr := purgeWorkspaceSecretCache(ctx, &workspace.Resolved{Name: p.d.Name})
		purgeWorkspaceAgentStateVersions(p.d.stateDir)
		if err := vm.RemoveTree(p.d.stateDir); err != nil {
			return errors.Join(purgeErr, fmt.Errorf("delete VM state: %w", err))
		}
		return purgeErr
	}
	var own, built []string
	for _, part := range p.parts {
		for _, path := range part.paths {
			if strings.HasPrefix(path, builder+string(filepath.Separator)) {
				built = append(built, path)
			} else {
				own = append(own, path)
			}
		}
	}
	errs := []error{removePaths(own)}
	if len(built) > 0 {
		err := withIdleBuilder(builder, func() error { return removePaths(built) })
		errs = append(errs, skipBusyBuilder(err, "the builder of workspace "+p.d.Name))
	}
	return errors.Join(errs...)
}

// cleanShared deletes the selected shared parts: unused entries of the image
// and runtime caches, and the disk and logs of the shared builder unless it
// builds.
func cleanShared(cfg *config.Config, parts []diskPart) error {
	root := vmRootDir()
	specs, err := vmSpecs()
	if err != nil {
		return err
	}
	var builderPaths []string
	var errs []error
	for _, p := range parts {
		switch p.Clean {
		case cleanImages:
			if _, err := vm.CleanImages(filepath.Join(root, "images"), imageKeep(specs)); err != nil {
				errs = append(errs, fmt.Errorf("clean VM image cache: %w", err))
			}
		case cleanRuntime:
			if p.Name == binariesPartName {
				errs = append(errs, cleanDownloadedBinaries(cfg))
			} else {
				errs = append(errs, cleanRuntimes(root, runtimeKeep(specs, configuredRuntime(cfg)...)))
			}
		default:
			builderPaths = append(builderPaths, p.paths...)
		}
	}
	if len(builderPaths) > 0 {
		err := withIdleBuilder(sharedBuilderDir(root), func() error { return removePaths(builderPaths) })
		if err := skipBusyBuilder(err, "the shared builder"); err != nil {
			errs = append(errs, fmt.Errorf("shared builder: %w", err))
		}
	}
	return errors.Join(errs...)
}

// cleanRuntimes deletes the VM runtimes and guest binaries under root that
// keep does not list. A start picks its runtime before it builds the image
// but records it in its spec only when the VM boots, so while any VM under
// root starts, the runtimes stay. A start that begins later touches its
// runtime, which the grace period of vm.CleanCacheDirs then keeps.
func cleanRuntimes(root string, keep []string) error {
	starting, err := startingVM(root)
	if err != nil {
		return fmt.Errorf("clean VM runtimes: %w", err)
	}
	if starting != "" {
		_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: unused VM runtimes are kept: the VM in %s is starting and may need one of them\n", starting)
		return nil
	}
	var errs []error
	for _, sub := range runtimeCacheDirs {
		if _, err := vm.CleanCacheDirs(filepath.Join(root, sub), keep); err != nil {
			errs = append(errs, fmt.Errorf("clean VM %s cache: %w", sub, err))
		}
	}
	return errors.Join(errs...)
}

// cleanDownloadedBinaries deletes the cached binary downloads that neither
// the defaults nor any workspace configures.
func cleanDownloadedBinaries(cfg *config.Config) error {
	keep, err := configuredBinaryHashes(cfg)
	if err != nil {
		return fmt.Errorf("clean downloaded binaries: %w", err)
	}
	if _, err := cleanBinaryCache(binaryCacheDir(), keep); err != nil {
		return fmt.Errorf("clean downloaded binaries: %w", err)
	}
	return nil
}

// configuredRuntime lists the runtime files a start uses without unpacking
// them: the runner and lib dir set in the [vm] section or provided by the
// jailoc package, and the guest binary next to the runner that builds
// without an embedded guest use. They may live in the runtime cache, which
// the next start would not refill.
func configuredRuntime(cfg *config.Config) []string {
	runner, libDir, embedded := selectVMRuntime(cfg, defaultVMRunner, defaultVMLibDir)
	if embedded {
		return nil
	}
	return append([]string{runner, filepath.Join(filepath.Dir(runner), guestbin.FileName)}, filepath.SplitList(libDir)...)
}

// startingVM returns the state directory of a VM under root, workspace or
// builder, whose start lock a jailoc process holds, or "" when none starts.
func startingVM(root string) (string, error) {
	dirs, err := vmStateDirs(root)
	if err != nil {
		return "", err
	}
	for _, dir := range dirs {
		held, err := startLockHeld(dir)
		if err != nil {
			return "", fmt.Errorf("%s: %w", dir, err)
		}
		if held {
			return dir, nil
		}
	}
	return "", nil
}

// skipBusyBuilder turns errBuilderBusy from builder what into a warning.
func skipBusyBuilder(err error, what string) error {
	if !errors.Is(err, errBuilderBusy) {
		return err
	}
	_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "WARNING: %s is skipped: %v\n", what, err)
	return nil
}

// withIdleBuilder runs fn while no build uses the builder VM in dir: it takes
// the build lock without waiting and checks that the builder neither starts
// nor runs. It returns errBuilderBusy otherwise.
func withIdleBuilder(dir string, fn func() error) error {
	lock, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return fmt.Errorf("open builder lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // G115: file descriptors fit in int
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return errBuilderBusy
		}
		return fmt.Errorf("take builder lock: %w", err)
	}
	held, err := startLockHeld(dir)
	if err != nil {
		return err
	}
	alive, err := vmAlive(dir)
	if err != nil {
		return err
	}
	if held || alive {
		return errBuilderBusy
	}
	return fn()
}

// removePaths deletes files and directory trees; missing ones are fine.
func removePaths(paths []string) error {
	var errs []error
	for _, path := range paths {
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("delete %s: %w", path, err))
			continue
		}
		if info.IsDir() {
			err = vm.RemoveTree(path)
		} else {
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("delete %s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}
