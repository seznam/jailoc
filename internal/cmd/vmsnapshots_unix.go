//go:build darwin || linux

package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fatih/color"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

// guestGitConfig is the destination of the ~/.gitconfig default snapshot.
const guestGitConfig = guestHome + "/.gitconfig"

// guestKnownHosts is the destination of the known_hosts default snapshot that
// accompanies the SSH agent.
const guestKnownHosts = guestHome + "/.ssh/known_hosts"

// snapshot is a copy of a host file or directory bound read-only into the
// guest. When data is not nil it is the content of the copy, generated from
// the host file. include, when not nil, names the entries of a directory in
// the copy (see agent.IncludeMatch); exclude names entries left out of it,
// relative to it; extra holds files added to a directory copy that its
// source does not have, by relative path. scan is how the copy is checked
// for secrets before the VM gets it.
type snapshot struct {
	config.Mount
	data    []byte
	include []string
	exclude []string
	extra   map[string][]byte
	scan    scanKind
	// via is the host path of the agent configuration file that names the
	// snapshot's file (see agentReferenceSnapshots), or "".
	via string
	// regular marks a file that agent configuration names: staging copies it
	// only while it is still the regular file info describes and does not
	// follow a symbolic link that replaced it.
	regular bool
	info    fs.FileInfo
	// binary, when not nil, is a downloaded executable that stands in for a
	// host source (see binarySnapshots).
	binary *config.Binary
	// patch, when not nil, rewrites the staged copy of the host file before
	// it is checked for secrets (see withClaudeBypass).
	patch func([]byte) ([]byte, error)
}

// vmSnapshots returns the workspace snapshots: the Git configuration
// (git_config, see gitConfigSnapshots), known_hosts (ssh_auth_sock) and the
// agent configuration (import_agent_config, see agentConfigSnapshots) with
// the files it names (see agentReferenceSnapshots) as default snapshots,
// overridden by configured snapshots, and the workspace binaries. stageSnapshots
// checks the copies of the Git and agent configuration for secrets.
func vmSnapshots(ws *workspace.Resolved, shares []vm.Share) ([]snapshot, error) {
	var defaults []snapshot
	home, homeErr := os.UserHomeDir()
	if ws.GitConfig && homeErr == nil {
		defaults = gitConfigSnapshots(home, os.Getenv("XDG_CONFIG_HOME"), ws.GitConfigKeys, func(format string, args ...any) {
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "warning: workspace %q: git_config: "+format+"\n", append([]any{ws.Name}, args...)...)
		})
	}
	if ws.SSHAuthSock && homeErr == nil {
		if src := filepath.Join(home, ".ssh", "known_hosts"); isRegularFile(src) {
			defaults = append(defaults, snapshot{Mount: mountOf(src, guestKnownHosts)})
		}
	}
	// A configured snapshot replaces the default with the same destination even
	// when it names the same source.
	explicit := make(map[string]bool, len(ws.Snapshots))
	for _, spec := range ws.Snapshots {
		if m, err := config.ParseMount(spec); err == nil {
			explicit[filepath.Clean(m.Container)] = true
		}
	}
	if ws.ImportAgentConfig && homeErr == nil {
		defaults = append(defaults, agentConfigSnapshots(ws.Agent, home, shares)...)
		taken := make(map[string]bool, len(defaults))
		for _, d := range defaults {
			taken[d.Container] = true
		}
		// Configured snapshots replace agent configuration, so jailoc follows
		// references only in the files it still copies.
		configured := slices.Sorted(maps.Keys(explicit))
		refs := agentReferenceSnapshots(ws.Agent, home, shares, configured, taken, func(format string, args ...any) {
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "warning: workspace %q: import_agent_config: "+format+"\n", append([]any{ws.Name}, args...)...)
		})
		printReferences(ws.Name, home, refs)
		defaults = append(defaults, refs...)
	}
	specs := make([]string, 0, len(defaults))
	byDest := make(map[string]snapshot, len(defaults))
	for _, d := range defaults {
		specs = append(specs, d.Host+":"+d.Container+":ro")
		byDest[d.Container] = d
	}
	merged, err := config.MergeMounts(specs, ws.Snapshots)
	if err != nil {
		return nil, fmt.Errorf("workspace %q: merge snapshots: %w", ws.Name, err)
	}
	snapshots := make([]snapshot, 0, len(merged))
	var configured []string
	for _, spec := range merged {
		m, err := config.ParseMount(spec)
		if err != nil {
			return nil, fmt.Errorf("workspace %q: %w", ws.Name, err)
		}
		host, err := config.ExpandPath(m.Host)
		if err != nil {
			return nil, fmt.Errorf("workspace %q: expand snapshot source %q: %w", ws.Name, m.Host, err)
		}
		m.Host = host
		m.Container = filepath.Clean(m.Container)
		if d, ok := byDest[m.Container]; ok && !explicit[m.Container] {
			snapshots = append(snapshots, d)
			continue
		}
		snapshots = append(snapshots, snapshot{Mount: m})
		configured = append(configured, m.Container)
	}
	snapshots = append(snapshots, binarySnapshots(ws)...)
	// A configured snapshot of a directory, such as ~/.config/git, replaces
	// the default snapshots inside it, and binds before any explicit child
	// override inside it.
	snapshots = slices.DeleteFunc(snapshots, func(s snapshot) bool {
		_, ok := byDest[s.Container]
		return ok && !explicit[s.Container] && slices.ContainsFunc(configured, func(c string) bool {
			return strings.HasPrefix(s.Container, c+"/")
		})
	})
	withClaudeBypass(ws, snapshots)
	slices.SortStableFunc(snapshots, func(a, b snapshot) int {
		return cmp.Compare(strings.Count(a.Container, "/"), strings.Count(b.Container, "/"))
	})
	return snapshots, nil
}

// checkSnapshots rejects snapshots whose destination overlaps a shared path:
// binding into a share would create a mount point on the host, and binding
// over a share's parent would hide the share.
func checkSnapshots(ws *workspace.Resolved, snapshots []snapshot, shares []vm.Share) error {
	for _, c := range snapshots {
		if overlaps(c.Container, guest.Dir) {
			return fmt.Errorf("workspace %q: snapshot destination %q is reserved by jailoc", ws.Name, c.Container)
		}
		for _, s := range shares {
			if p := s.GuestPath; p != "" && overlaps(c.Container, p) {
				return fmt.Errorf("workspace %q: snapshot destination %q overlaps the shared path %q", ws.Name, c.Container, p)
			}
		}
	}
	for i, c := range snapshots {
		if c.binary == nil {
			continue
		}
		for j, o := range snapshots {
			if i != j && overlaps(c.Container, o.Container) {
				return fmt.Errorf("workspace %q: binary %q destination %q overlaps the snapshot destination %q", ws.Name, c.binary.Name, c.Container, o.Container)
			}
		}
	}
	return nil
}

func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// agentConfigSnapshots returns the import_agent_config snapshots of the harness: its
// host configuration files that exist, limited to the entries of a
// directory that its include list names. A file whose destination overlaps a
// share, such as a mounted or profile state directory, is left out: the agent
// reads it from the share. The copy of the agent's configuration directory
// gets the .gitignore the agent would otherwise write into it.
func agentConfigSnapshots(h agent.Harness, home string, shares []vm.Share) []snapshot {
	var out []snapshot
	for _, cf := range h.ConfigFiles {
		src := filepath.Join(home, filepath.FromSlash(cf.Path))
		info, err := os.Stat(src) //nolint:gosec // G703: agent configuration in the user's home
		if err != nil || (cf.Include != nil && !info.IsDir()) {
			continue
		}
		dest := guestHome + "/" + cf.Path
		if overlaps(dest, guest.Dir) || slices.ContainsFunc(shares, func(s vm.Share) bool {
			return s.GuestPath != "" && overlaps(dest, s.GuestPath)
		}) {
			continue
		}
		s := snapshot{Mount: mountOf(src, dest), include: cf.Include, exclude: cf.Exclude, scan: agentSecretScan}
		if info.IsDir() {
			if len(cf.Extra) > 0 {
				s.extra = make(map[string][]byte, len(cf.Extra)+1)
				for name, content := range cf.Extra {
					s.extra[name] = []byte(content)
				}
			}
			if dest == h.ConfigDir && h.ConfigGitignore != "" {
				if s.extra == nil {
					s.extra = map[string][]byte{}
				}
				if _, ok := s.extra[".gitignore"]; !ok {
					s.extra[".gitignore"] = []byte(h.ConfigGitignore)
				}
			}
		}
		out = append(out, s)
	}
	return out
}

// snapshotsDir is the directory of the staged snapshots inside the guest
// data directory.
const snapshotsDir = "snapshots"

// snapshotsStagingDir is the directory in the workspace state directory, not
// shared with the guest, where a new generation of staged snapshots is
// copied and checked before it is published.
const snapshotsStagingDir = "snapshots-staging"

// stageSnapshots copies every snapshot source into a new generation directory
// of the staged snapshots, checks the copies of the Git and agent
// configuration for secrets (see scanStaged) and returns the guest bind
// list. The generation is built in snapshotsStagingDir, which a running
// guest cannot read, and moved into the read-only guest data directory only
// when the check passes; otherwise it is removed. Generations other than
// keep, the one the running guest binds, are removed. A new directory per
// generation keeps the guest from reading stale virtio-fs entries. Every
// write goes through an os.Root that does not follow links out of the
// directory.
func stageSnapshots(ctx context.Context, ws *workspace.Resolved, stateDir string, snapshots []snapshot, keep string) ([]guest.Snapshot, error) {
	ro, err := vm.OpenGuestReadOnly(stateDir)
	if err != nil {
		return nil, fmt.Errorf("workspace %q: %w", ws.Name, err)
	}
	_ = ro.Close() // only creates the directory
	guestRO, err := filepath.Rel(stateDir, vm.GuestReadOnlyDir(stateDir))
	if err != nil {
		return nil, fmt.Errorf("workspace %q: %w", ws.Name, err)
	}
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, fmt.Errorf("workspace %q: open state directory: %w", ws.Name, err)
	}
	defer func() { _ = root.Close() }()
	published := path.Join(filepath.ToSlash(guestRO), snapshotsDir)
	if err := root.MkdirAll(published, 0o700); err != nil {
		return nil, fmt.Errorf("workspace %q: create staged snapshots: %w", ws.Name, err)
	}
	entries, err := fs.ReadDir(root.FS(), published)
	if err != nil {
		return nil, fmt.Errorf("workspace %q: read staged snapshots: %w", ws.Name, err)
	}
	for _, e := range entries {
		if e.Name() != keep {
			if err := root.RemoveAll(path.Join(published, e.Name())); err != nil {
				return nil, fmt.Errorf("workspace %q: clear staged snapshots: %w", ws.Name, err)
			}
		}
	}
	if err := root.RemoveAll(snapshotsStagingDir); err != nil {
		return nil, fmt.Errorf("workspace %q: clear staged snapshots: %w", ws.Name, err)
	}
	if len(snapshots) == 0 {
		return nil, nil
	}
	if err := root.Mkdir(snapshotsStagingDir, 0o700); err != nil {
		return nil, fmt.Errorf("workspace %q: create staged snapshots: %w", ws.Name, err)
	}
	defer func() { _ = root.RemoveAll(snapshotsStagingDir) }()
	gen := strconv.FormatInt(time.Now().UnixNano(), 10)
	genDir := path.Join(snapshotsStagingDir, gen)
	if err := root.Mkdir(genDir, 0o700); err != nil {
		return nil, fmt.Errorf("workspace %q: create staged snapshots: %w", ws.Name, err)
	}
	binds := make([]guest.Snapshot, 0, len(snapshots))
	// staged holds the staged directory of each bind, dsts the staged copy
	// of each snapshot.
	var staged []string
	dsts := make([]string, 0, len(snapshots))
	for i, c := range snapshots {
		if p := slices.IndexFunc(binds, func(b guest.Snapshot) bool {
			return strings.HasPrefix(c.Container, b.Target+"/")
		}); p >= 0 {
			rel := strings.TrimPrefix(c.Container, binds[p].Target+"/")
			if err := stageChildSnapshot(ctx, root, staged[p], rel, c); err != nil {
				return nil, fmt.Errorf("workspace %q: snapshot %q: %w", ws.Name, c.label(), err)
			}
			dsts = append(dsts, path.Join(staged[p], rel))
			continue
		}
		dst := path.Join(genDir, strconv.Itoa(i))
		if err := stageSnapshot(ctx, root, c, dst); err != nil {
			return nil, fmt.Errorf("workspace %q: snapshot %q: %w", ws.Name, c.label(), err)
		}
		staged = append(staged, dst)
		dsts = append(dsts, dst)
		binds = append(binds, guest.Snapshot{Source: path.Join(guest.SnapshotsDir, gen, strconv.Itoa(i)), Target: c.Container})
	}
	if err := scanStaged(ws, root.FS(), snapshots, dsts); err != nil {
		return nil, err
	}
	if err := root.Rename(genDir, path.Join(published, gen)); err != nil {
		return nil, fmt.Errorf("workspace %q: publish staged snapshots: %w", ws.Name, err)
	}
	return binds, nil
}

// stageChildSnapshot stages c at rel inside the staged directory parentDst,
// replacing any entry already there without following symbolic links.
func stageChildSnapshot(ctx context.Context, root *os.Root, parentDst, rel string, c snapshot) error {
	sub, err := root.OpenRoot(parentDst)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Close() }()
	dir := ""
	for part := range strings.SplitSeq(path.Dir(rel), "/") {
		if part == "." || part == "" {
			continue
		}
		dir = path.Join(dir, part)
		info, err := sub.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if err := sub.Mkdir(dir, 0o755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
	}
	if err := sub.RemoveAll(rel); err != nil {
		return err
	}
	return stageSnapshot(ctx, sub, c, rel)
}

// stageSnapshot writes the generated content of c, or copies its source, or
// fetches its binary, to dst inside root.
func stageSnapshot(ctx context.Context, root *os.Root, c snapshot, dst string) error {
	if c.binary != nil {
		return stageBinary(ctx, root, *c.binary, dst)
	}
	if c.regular {
		return copyReferenced(root, c.Host, dst, c.info)
	}
	if c.data == nil {
		// A checked copy keeps one byte past the limit of the check, which
		// then refuses the file instead of jailoc copying all of it.
		var limit int64
		if c.scan != noSecretScan {
			limit = maxScanSize + 1
		}
		if err := copyTree(root, c.Host, dst, c.include, c.exclude, c.extra, limit); err != nil {
			return err
		}
		if c.patch != nil {
			return patchStaged(root, c, dst)
		}
		return nil
	}
	return writeStaged(root, dst, c.data)
}

// writeStaged writes data to the new file dst inside root.
func writeStaged(root *os.Root, dst string, data []byte) error {
	// The agent must read the file in the guest, where its owner may show as
	// root. The snapshot directories, created 0700, keep it from other host
	// users.
	out, err := root.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create staged file: %w", err)
	}
	if _, err := out.Write(data); err != nil {
		_ = out.Close()
		return fmt.Errorf("write staged file: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("close staged file: %w", err)
	}
	return nil
}

// snapshotGeneration returns the staging generation that binds come from.
func snapshotGeneration(binds []guest.Snapshot) string {
	if len(binds) == 0 {
		return ""
	}
	rel := strings.TrimPrefix(binds[0].Source, guest.SnapshotsDir+"/")
	gen, _, _ := strings.Cut(rel, "/")
	return gen
}

// copyTree copies a host file or directory to dst inside root. Symbolic
// links inside a directory are copied as links; sockets, devices and pipes
// are skipped. The entries of a directory are limited to include and exclude
// as in walkSnapshot, and files in extra are added where the directory has
// none. A positive limit bounds the bytes copied of each file.
func copyTree(root *os.Root, src, dst string, include, exclude []string, extra map[string][]byte, limit int64) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyRegular(root, src, dst, info.Mode().Perm(), limit)
	}
	err = walkSnapshot(src, include, exclude, func(p, rel string, d fs.DirEntry) error {
		target := path.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return root.MkdirAll(target, info.Mode().Perm()|0o700)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return root.Symlink(link, target)
		case d.Type().IsRegular():
			return copyRegular(root, p, target, info.Mode().Perm(), limit)
		default:
			_, _ = color.New(color.FgYellow).Fprintf(os.Stderr, "warning: snapshot skips %s (not a regular file, directory or symlink)\n", p)
			return nil
		}
	})
	if err != nil {
		return err
	}
	for name, data := range extra {
		if err := addFile(root, path.Join(dst, name), data); err != nil {
			return err
		}
	}
	return nil
}

// walkSnapshot calls fn for the host directory src, with symbolic links in
// it resolved, and the entries of the snapshot copy of it, parents first:
// the entries that include names (all when nil) and the directories above
// them, without those named in exclude. rel is the slash-separated path of
// p relative to src, "." for src itself.
func walkSnapshot(src string, include, exclude []string, fn func(p, rel string, d fs.DirEntry) error) error {
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("resolve snapshot directory %q: %w", src, err)
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		skip := slices.Contains(exclude, rel)
		if include != nil && rel != "." && !skip {
			included, inside := agent.IncludeMatch(include, rel)
			skip = !included && (!inside || !d.IsDir())
		}
		if skip {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		return fn(p, rel, d)
	})
}

// addFile writes data to the new file dst inside root, leaving an existing
// entry in place.
func addFile(root *os.Root, dst string, data []byte) error {
	out, err := root.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := out.Write(data); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// copyRegular copies the host file src to dst inside root, at most limit
// bytes when limit is positive.
func copyRegular(root *os.Root, src, dst string, perm fs.FileMode, limit int64) error {
	in, err := os.Open(src) //nolint:gosec // G304: user-configured copy source
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := root.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm|0o400)
	if err != nil {
		return err
	}
	var r io.Reader = in
	if limit > 0 {
		r = io.LimitReader(in, limit)
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// copyReferenced copies the host file src, which agent configuration names,
// to dst inside root. It fails when src is no longer the regular file want
// that agentReferenceSnapshots checked, without following a symbolic link
// or blocking on a pipe that replaced it or a directory above it. Like a
// checked tree, it copies at most one byte past the limit of the check.
func copyReferenced(root *os.Root, src, dst string, want fs.FileInfo) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: checked file under the home directory
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", src, err)
	}
	if !info.Mode().IsRegular() || want == nil || !os.SameFile(info, want) {
		return fmt.Errorf("%s is no longer the file that the agent configuration names", src)
	}
	out, err := root.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()|0o400)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(in, maxScanSize+1)); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path) //nolint:gosec // G703: user-configured copy source
	return err == nil && info.Mode().IsRegular()
}
