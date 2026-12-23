//go:build darwin || linux

package cmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
)

const (
	// duGuestProtocol is the first guest protocol that answers
	// `jailoc-guest du`.
	duGuestProtocol = 8
	// duGuestTimeout bounds the guest query of one workspace, which walks
	// its ~/.cache.
	duGuestTimeout = 30 * time.Second
	// duGuestMaxOutput bounds the du output the host reads: three file
	// systems and at most guest.DuMaxEntries names.
	duGuestMaxOutput = 16 << 10
)

// diskPart is an entry of a jailoc directory as `jailoc du` reports it, with
// the `jailoc clean` category that removes it, "" when clean never does.
type diskPart struct {
	Name  string `json:"name"`
	Clean string `json:"clean,omitempty"`
	vm.Usage
	paths []string
}

// workspaceDisk is the disk use of one workspace state directory.
type workspaceDisk struct {
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
	Running    bool   `json:"running"`
	vm.Usage
	Parts      []diskPart      `json:"parts"`
	Guest      *guest.DuReport `json:"guest,omitempty"`
	GuestError string          `json:"guest_error,omitempty"`
	stateDir   string
}

// sharedDisk is the disk use of what the workspaces share.
type sharedDisk struct {
	vm.Usage
	Parts []diskPart `json:"parts"`
}

// diskReport is the output of `jailoc du`.
type diskReport struct {
	Workspaces []workspaceDisk `json:"workspaces"`
	Shared     *sharedDisk     `json:"shared,omitempty"`
	Total      vm.Usage        `json:"total"`
}

// workspaceParts lists the entries of the workspace state directory stateDir.
func workspaceParts(stateDir string) ([]diskPart, error) {
	legacy, err := legacyHomes(stateDir)
	if err != nil {
		return nil, err
	}
	builder := isolatedBuilderDir(stateDir)
	return []diskPart{
		{Name: "agent state", paths: []string{vm.StateDiskPath(stateDir)}},
		{Name: "cache disk", Clean: cleanCache, paths: []string{vm.CacheDiskPath(stateDir)}},
		{Name: "docker disk", Clean: cleanDocker, paths: []string{vm.DockerDiskPath(stateDir)}},
		{Name: "tmp disk", Clean: cleanTmp, paths: []string{vm.TmpDiskPath(stateDir)}},
		{Name: "builder disk", Clean: cleanBuilder, paths: []string{vm.DockerDiskPath(builder)}},
		{Name: "archived homes", Clean: cleanLegacyHome, paths: legacy},
		{Name: "logs", Clean: cleanLogs, paths: append(vmLogs(stateDir), vmLogs(builder)...)},
	}, nil
}

// legacyHomes lists the archived home directories legacy-home and
// legacy-home-<n> in stateDir. It reads the directory rather than globbing so
// that metacharacters in stateDir cannot select other directories.
func legacyHomes(stateDir string) ([]string, error) {
	entries, err := os.ReadDir(stateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list archived home directories: %w", err)
	}
	var paths []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), legacyHomeName) {
			paths = append(paths, filepath.Join(stateDir, e.Name()))
		}
	}
	return paths, nil
}

// sharedParts lists the entries of the VM root directory root that the
// workspaces share.
func sharedParts(root string) []diskPart {
	runtime := make([]string, 0, len(runtimeCacheDirs))
	for _, sub := range runtimeCacheDirs {
		runtime = append(runtime, filepath.Join(root, sub))
	}
	builder := sharedBuilderDir(root)
	return []diskPart{
		{Name: "image cache", Clean: cleanImages, paths: []string{filepath.Join(root, "images")}},
		{Name: "VM runtimes", Clean: cleanRuntime, paths: runtime},
		{Name: binariesPartName, Clean: cleanRuntime, paths: []string{filepath.Join(root, "binaries")}},
		{Name: "builder disk", Clean: cleanBuilder, paths: []string{vm.DockerDiskPath(builder)}},
		{Name: "logs", Clean: cleanLogs, paths: vmLogs(builder)},
	}
}

// vmLogs lists the host logs of the VM in stateDir. They hold the history
// `jailoc logs` and `jailoc traffic` show, nothing the VM needs.
func vmLogs(stateDir string) []string {
	logs := []string{
		upLogPath(stateDir),
		filepath.Join(stateDir, "supervisor.log"),
		vm.TrafficLog(stateDir),
		vm.TrafficLog(stateDir) + ".1",
		vm.VMLogPath(stateDir),
	}
	return append(logs, vm.ConsoleLogPaths(stateDir)...)
}

// measureParts measures parts and the whole of roots. What the parts do not
// cover becomes an "other" part, which clean never removes.
func measureParts(parts []diskPart, roots ...string) ([]diskPart, vm.Usage, error) {
	var covered vm.Usage
	for i := range parts {
		u, err := vm.DiskUsage(parts[i].paths...)
		if err != nil {
			return nil, vm.Usage{}, err
		}
		parts[i].Usage = u
		covered.Add(u)
	}
	total, err := vm.DiskUsage(roots...)
	if err != nil {
		return nil, vm.Usage{}, err
	}
	slices.SortStableFunc(parts, func(a, b diskPart) int { return cmp.Compare(b.Allocated, a.Allocated) })
	return append(parts, diskPart{Name: "other", Usage: total.Sub(covered)}), total, nil
}

// workspaceStateNames lists the workspaces with a VM state directory, or just
// name when it is set. A named workspace must be configured or have state.
func workspaceStateNames(cfg *config.Config, name string) ([]string, error) {
	if name != "" {
		_, configured := cfg.Workspaces[name]
		if _, err := os.Stat(vmStateDir(name)); errors.Is(err, fs.ErrNotExist) && !configured {
			return nil, fmt.Errorf("workspace %q is not configured and has no VM state", name)
		}
		return []string{name}, nil
	}
	dir := filepath.Join(vmRootDir(), "workspaces")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list workspace VMs: %w", err)
	}
	var names []string
	for _, e := range entries {
		isState, err := isStateDirEntry(dir, e)
		if err != nil {
			return nil, err
		}
		if isState {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// measureWorkspace measures the state directory of workspace name.
func measureWorkspace(cfg *config.Config, name string) (workspaceDisk, error) {
	stateDir := vmStateDir(name)
	_, configured := cfg.Workspaces[name]
	d := workspaceDisk{Name: name, Configured: configured, stateDir: stateDir}
	running, err := vmAlive(stateDir)
	if err != nil {
		return d, fmt.Errorf("workspace %q: %w", name, err)
	}
	d.Running = running
	parts, err := workspaceParts(stateDir)
	if err != nil {
		return d, fmt.Errorf("workspace %q: %w", name, err)
	}
	if d.Parts, d.Usage, err = measureParts(parts, stateDir); err != nil {
		return d, fmt.Errorf("workspace %q: %w", name, err)
	}
	return d, nil
}

// measureShared measures what the workspaces share: the VM root directory
// without the workspace state directories, and the agent profiles.
func measureShared() (*sharedDisk, error) {
	root := vmRootDir()
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list %s: %w", root, err)
	}
	var roots []string
	for _, e := range entries {
		if e.Name() != "workspaces" {
			roots = append(roots, filepath.Join(root, e.Name()))
		}
	}
	parts, total, err := measureParts(sharedParts(root), roots...)
	if err != nil {
		return nil, err
	}
	profiles, err := vm.DiskUsage(profilesDir())
	if err != nil {
		return nil, err
	}
	total.Add(profiles)
	parts = append(parts, diskPart{Name: "agent profiles", Usage: profiles})
	return &sharedDisk{Usage: total, Parts: parts}, nil
}

// measureDisk measures the workspace state directories, or only that of
// workspace name, and, without a name, what the workspaces share.
func measureDisk(cfg *config.Config, name string) (diskReport, error) {
	var r diskReport
	names, err := workspaceStateNames(cfg, name)
	if err != nil {
		return r, err
	}
	for _, n := range names {
		d, err := measureWorkspace(cfg, n)
		if err != nil {
			return r, err
		}
		r.Workspaces = append(r.Workspaces, d)
		r.Total.Add(d.Usage)
	}
	slices.SortStableFunc(r.Workspaces, func(a, b workspaceDisk) int { return cmp.Compare(b.Allocated, a.Allocated) })
	if name == "" {
		if r.Shared, err = measureShared(); err != nil {
			return r, err
		}
		r.Total.Add(r.Shared.Usage)
	}
	return r, nil
}

// duVM prints what takes disk space in the VM directories, for workspace
// name or, when it is "", for all workspaces and what they share.
func duVM(ctx context.Context, cfg *config.Config, name string, asJSON bool, w io.Writer) error {
	r, err := measureDisk(cfg, name)
	if err != nil {
		return err
	}
	for i := range r.Workspaces {
		if r.Workspaces[i].Running {
			r.Workspaces[i].Guest, r.Workspaces[i].GuestError = guestDu(ctx, r.Workspaces[i].stateDir)
		}
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return fmt.Errorf("write disk usage: %w", err)
		}
		return nil
	}
	return printDiskReport(w, r)
}

// guestDu asks the running VM in stateDir what fills its disks. Failures
// come back as a message: the host view stays useful without it.
func guestDu(ctx context.Context, stateDir string) (*guest.DuReport, string) {
	spec, err := vm.ReadSpec(stateDir)
	if err != nil {
		return nil, err.Error()
	}
	if spec.GuestProtocol < duGuestProtocol {
		return nil, "the running guest predates it; `jailoc restart` updates it"
	}
	ctx, cancel := context.WithTimeout(ctx, duGuestTimeout)
	defer cancel()
	client, err := vm.DialSSH(ctx, stateDir)
	if err != nil {
		return nil, err.Error()
	}
	defer func() { _ = client.Close() }()
	out, err := sshOutputBounded(ctx, client, []string{guest.BinaryPath, "du"}, duGuestMaxOutput)
	if err != nil {
		return nil, err.Error()
	}
	rep, err := parseGuestDu(out)
	if err != nil {
		return nil, err.Error()
	}
	return rep, ""
}

// parseGuestDu decodes the output of `jailoc-guest du`. The guest is
// untrusted: the output must be exactly one JSON object with known file
// systems of possible sizes and at most guest.DuMaxEntries plain names.
func parseGuestDu(out []byte) (*guest.DuReport, error) {
	var raw struct {
		Filesystems map[string]json.RawMessage `json:"filesystems"`
		Cache       []struct {
			Name      *string `json:"name"`
			Allocated *uint64 `json:"allocated_bytes"`
		} `json:"cache"`
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse guest disk usage: %w", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse guest disk usage: unexpected data after the report")
	}
	if raw.Filesystems == nil || raw.Cache == nil {
		return nil, errors.New("parse guest disk usage: missing filesystems or cache")
	}
	if len(raw.Cache) > guest.DuMaxEntries {
		return nil, fmt.Errorf("parse guest disk usage: more than %d cache entries", guest.DuMaxEntries)
	}
	rep := &guest.DuReport{Filesystems: map[string]guest.TmpUsage{}, Cache: []guest.DuEntry{}}
	for key, data := range raw.Filesystems {
		if !slices.Contains(guestDuFilesystems, key) {
			return nil, fmt.Errorf("parse guest disk usage: unknown file system %q", escapeVisible(key))
		}
		u, err := parseTmpUsage(data)
		if err != nil {
			return nil, fmt.Errorf("parse guest disk usage of %s: %w", key, err)
		}
		rep.Filesystems[key] = u
	}
	for _, e := range raw.Cache {
		if e.Name == nil || e.Allocated == nil {
			return nil, errors.New("parse guest disk usage: cache entry without name or allocated_bytes")
		}
		if *e.Name == "" || *e.Name == "." || *e.Name == ".." || strings.ContainsRune(*e.Name, '/') {
			return nil, fmt.Errorf("parse guest disk usage: invalid cache entry name %q", escapeVisible(*e.Name))
		}
		rep.Cache = append(rep.Cache, guest.DuEntry{Name: *e.Name, AllocatedBytes: *e.Allocated})
	}
	return rep, nil
}

// guestDuFilesystems are the file systems `jailoc-guest du` reports, in the
// order du prints them, with the guest path each one is mounted at.
var (
	guestDuFilesystems = []string{"cache", "tmp", "docker"}
	guestDuMounts      = map[string]string{"cache": "~/.cache", "tmp": "/tmp", "docker": "/var/lib/docker"}
)

// printDiskReport writes r as a table, then what the running guests report.
func printDiskReport(w io.Writer, r diskReport) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(name string, u vm.Usage, clean string) {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, formatBytes(u.Allocated), formatBytes(u.Apparent), clean)
	}
	parts := func(ps []diskPart) {
		for _, p := range ps {
			if p.Allocated == 0 && p.Apparent == 0 {
				continue
			}
			row("  "+p.Name, p.Usage, cmp.Or(p.Clean, "-"))
		}
	}
	_, _ = fmt.Fprintln(tw, "\tALLOCATED\tAPPARENT\tCLEAN")
	for _, d := range r.Workspaces {
		status := "stopped"
		if d.Running {
			status = "running"
		}
		if !d.Configured {
			status += ", not configured"
		}
		row(fmt.Sprintf("%s (%s)", d.Name, status), d.Usage, "")
		parts(d.Parts)
	}
	if r.Shared != nil {
		row("shared", r.Shared.Usage, "")
		parts(r.Shared.Parts)
	}
	if len(r.Workspaces) > 1 || r.Shared != nil {
		row("total", r.Total, "")
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write disk usage: %w", err)
	}
	if r.Total.Unreadable > 0 {
		_, _ = fmt.Fprintf(w, "\n%d director(ies) could not be read; their sizes are missing.\n", r.Total.Unreadable)
	}
	for _, d := range r.Workspaces {
		if d.Running {
			printGuestDu(w, d)
		}
	}
	return nil
}

// printGuestDu writes what the guest of the running workspace d reports. The
// cache entry names come from the guest and are escaped.
func printGuestDu(w io.Writer, d workspaceDisk) {
	if d.Guest == nil {
		_, _ = fmt.Fprintf(w, "\nInside %s: usage unknown (%s)\n", d.Name, escapeVisible(d.GuestError))
		return
	}
	_, _ = fmt.Fprintf(w, "\nInside %s:\n", d.Name)
	for _, key := range guestDuFilesystems {
		if u, ok := d.Guest.Filesystems[key]; ok {
			_, _ = fmt.Fprintf(w, "  %-16s %s of %s used, %s free\n", guestDuMounts[key], tmpBytes(u.UsedBytes), tmpBytes(u.CapacityBytes), tmpBytes(u.AvailableBytes))
		}
	}
	if len(d.Guest.Cache) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, "  largest in ~/.cache:")
	for _, e := range d.Guest.Cache {
		_, _ = fmt.Fprintf(w, "    %-24s %s\n", escapeVisible(e.Name), tmpBytes(e.AllocatedBytes))
	}
}
