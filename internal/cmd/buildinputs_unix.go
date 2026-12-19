//go:build darwin || linux

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/fatih/color"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/docker"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

// Kinds of build input, as error messages name them.
const (
	inputBaseDockerfile = "base Dockerfile"
	inputDockerfile     = "Dockerfile"
	inputContext        = "build context"
)

// buildInput is a local host path that the build of a workspace image reads.
// dir marks a build context, whose whole tree the build reads.
type buildInput struct {
	kind string
	path string
	dir  bool
}

// effectiveBuildInputs returns the local files and directories that
// ResolveAndLayerImage reads to build the image of ws: the [base] Dockerfile
// of the base image cascade, the workspace Dockerfile and its build context.
// Images used directly, Dockerfiles fetched from a URL and the empty context
// of a URL Dockerfile read nothing local. The paths are as the build receives
// them, not cleaned: a lexical clean would drop the effect of a symbolic link
// followed by "..".
func effectiveBuildInputs(cfg *config.Config, ws *workspace.Resolved) ([]buildInput, error) {
	var inputs []buildInput
	switch strategy, _ := resolveImageStrategy(ws.Image, cfg.Defaults.Image, ws.Dockerfile); strategy {
	case strategyDirectImage, strategyDefaultsDirect:
		return nil, nil
	case strategyCascade:
		if base := strings.TrimSpace(cfg.Base.Dockerfile); base != "" {
			local, err := docker.IsLocalDockerfile(base)
			if err != nil {
				return nil, fmt.Errorf("base dockerfile: %w", err)
			}
			if local {
				inputs = append(inputs, buildInput{kind: inputBaseDockerfile, path: base})
			}
		}
	}
	// The overlay is built only from a Dockerfile; without one the build
	// context is unused. The build uses the workspace paths as they are,
	// trimming them only to tell whether they are set, and so do the inputs.
	dockerfile := ws.Dockerfile
	if strings.TrimSpace(dockerfile) == "" {
		return inputs, nil
	}
	local, err := docker.IsLocalDockerfile(dockerfile)
	if err != nil {
		return nil, fmt.Errorf("workspace %q dockerfile: %w", ws.Name, err)
	}
	if local {
		inputs = append(inputs, buildInput{kind: inputDockerfile, path: dockerfile})
	}
	switch {
	case strings.TrimSpace(ws.BuildContext) != "":
		inputs = append(inputs, buildInput{kind: inputContext, path: ws.BuildContext, dir: true})
	case local:
		inputs = append(inputs, buildInput{kind: inputContext, path: filepath.Dir(dockerfile), dir: true})
	}
	return inputs, nil
}

// workspaceShare is a share of the VM of a workspace. state is the state
// directory of the VM for the exports it has without a share, the guest data
// directory and the boot root, which jailoc and go-microvm create below it.
// exactFile marks a path that names one writable regular file, such as the
// runner log or a disk image the runner opens read-write: the guest changes
// that file and its other hard links, not its parent directory or siblings.
type workspaceShare struct {
	workspace string
	share     vm.Share
	state     string
	exactFile bool
}

// workspaceExports returns what the VM of workspace name in stateDir exports
// to its guest: shares, the guest data directory, the desktop frames
// directory and the root file system it boots from, which the guest can
// change, and the exact files its runner can write (vm.RunnerWritableFiles):
// the disk images and the runner log, whose content and other hard links the
// guest controls.
func workspaceExports(name, stateDir string, shares []vm.Share, writableFiles []string) []workspaceShare {
	return vmExports(name, stateDir, []string{vm.GuestDataDir(stateDir), vm.DesktopFramesDir(stateDir)}, shares, writableFiles)
}

// builderExports is workspaceExports for an image builder VM, which shares
// only its control directory of the guest data directory
// (vm.BuilderControlDir). Its name, the label of the builder, has spaces, so
// it is no workspace name and no two builders share one.
func builderExports(label, stateDir string, shares []vm.Share, writableFiles []string) []workspaceShare {
	return vmExports(label, stateDir, []string{vm.BuilderControlDir(stateDir)}, shares, writableFiles)
}

// vmExports returns what the VM in stateDir exports to its guest: shares,
// dataDirs, the boot root and the runner files.
func vmExports(name, stateDir string, dataDirs []string, shares []vm.Share, writableFiles []string) []workspaceShare {
	exports := ownShares(name, shares)
	for _, d := range dataDirs {
		exports = append(exports, workspaceShare{workspace: name, share: vm.Share{HostPath: d}, state: stateDir})
	}
	exports = append(exports, workspaceShare{workspace: name, share: vm.Share{HostPath: vm.BootRootDir(stateDir)}, state: stateDir})
	for _, f := range writableFiles {
		exports = append(exports, workspaceShare{workspace: name, share: vm.Share{HostPath: f}, state: stateDir, exactFile: true})
	}
	return exports
}

// plannedRunnerFiles are the runner files (vm.RunnerWritableFiles) of the VM
// that ws and shares will boot, for the admission of a start before its image
// is built and its spec exists. They follow workspaceSpec: the state and cache
// disks workspaceStorageDisks selects, the tmp disk workspaceTmp asks for, and
// the Docker disk that configureVMDocker adds exactly when enable_docker is on
// (it fails the start otherwise).
func plannedRunnerFiles(ws *workspace.Resolved, shares []vm.Share) []string {
	stateDirs, cache := workspaceStorageDisks(ws, shares)
	return vm.RunnerWritableFiles(vm.Spec{
		Kind:      vm.KindWorkspace,
		StateDir:  vmStateDir(ws.Name),
		Docker:    ws.EnableDocker,
		StateDisk: len(stateDirs) > 0,
		CacheDisk: cache,
		Guest:     &guest.Config{Tmp: workspaceTmp(ws)},
	})
}

// ownShares are shares as the shares of workspace name.
func ownShares(name string, shares []vm.Share) []workspaceShare {
	owned := make([]workspaceShare, 0, len(shares)+1)
	for _, s := range shares {
		owned = append(owned, workspaceShare{workspace: name, share: s})
	}
	return owned
}

// pathTrace is a path as the kernel resolves it.
type pathTrace struct {
	// real is the path without symbolic links, ending in the components
	// that do not exist yet.
	real string
	// links are the symbolic links on the way, at their real paths.
	links []string
	// detours are the directories on the way that real does not run
	// through, which a later ".." left.
	detours []string
}

// tracePath resolves the absolute path one component at a time, as the
// kernel does: a symbolic link is followed before a later ".." goes up from
// its target, and a dangling link leads to the path its target would have.
// A missing component followed by ".." cannot be told apart from a link the
// guest creates later, so it fails, like a file followed by any component,
// also "/", "." and "..".
func tracePath(path string) (pathTrace, error) {
	var t pathTrace
	if !filepath.IsAbs(path) {
		return t, fmt.Errorf("resolve %s: not an absolute path", path)
	}
	var dirs []string
	done := func(real string) (pathTrace, error) {
		t.real = real
		for _, d := range dirs {
			if !pathWithin(real, d) && !slices.Contains(t.detours, d) {
				t.detours = append(t.detours, d)
			}
		}
		return t, nil
	}
	sep := string(filepath.Separator)
	cur, rest, hops := sep, strings.Split(path, sep), 0
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, part)
		info, err := os.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			if slices.Contains(rest, "..") {
				return t, fmt.Errorf("resolve %s: %s does not exist and the path goes up from it", path, next)
			}
			return done(filepath.Join(append([]string{next}, rest...)...))
		}
		if err != nil {
			return t, fmt.Errorf("resolve %s: %w", path, err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			if !info.IsDir() && len(rest) > 0 {
				// Even "/", "." and ".." after a file fail, which the dot
				// components above would skip.
				return t, fmt.Errorf("resolve %s: %s: %w", path, next, syscall.ENOTDIR)
			}
			cur = next
			dirs = append(dirs, next)
			continue
		}
		if hops++; hops > maxLinkHops {
			return t, fmt.Errorf("resolve %s: more than %d symbolic links", path, maxLinkHops)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return t, fmt.Errorf("resolve %s: %w", path, err)
		}
		t.links = append(t.links, next)
		if filepath.IsAbs(target) {
			cur = sep
		}
		rest = append(strings.Split(target, sep), rest...)
	}
	return done(cur)
}

// inDir reports whether the path p, free of symbolic links, lies in the
// directory dir, also free of them. Besides the names it compares the
// identity info of dir with the existing ancestors of p, which catches the
// other spellings of a directory on a case-insensitive file system and its
// bind mounts.
func inDir(p, dir string, info fs.FileInfo) bool {
	if pathWithin(p, dir) {
		return true
	}
	if info == nil {
		return false
	}
	for c := p; ; c = filepath.Dir(c) {
		if ci, err := os.Stat(c); err == nil && os.SameFile(ci, info) {
			return true
		}
		if c == filepath.Dir(c) {
			return false
		}
	}
}

// existingAncestor returns the file info of p or of its closest existing
// ancestor.
func existingAncestor(p string) fs.FileInfo {
	for c := p; ; c = filepath.Dir(c) {
		if info, err := os.Stat(c); err == nil {
			return info
		}
		if c == filepath.Dir(c) {
			return nil
		}
	}
}

// fileDevice returns the device that holds the file of info.
func fileDevice(info fs.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true //nolint:gosec,unconvert // G115: device numbers are not negative; Dev is int32 on darwin
}

// writableRoot is a read-write export with its real path.
type writableRoot struct {
	export workspaceShare
	real   string
	info   fs.FileInfo // nil while the directory does not exist
	// anchor and below name an implicit export from a directory that stays
	// when go-microvm replaces the root; see implicitAnchor.
	anchor string
	below  []string
	dev    uint64
	hasDev bool
}

// implicitAnchor returns the directory that locates the implicit export e,
// whose real path is real, and the names below it that lead to the export.
// That is the state directory, or "workspaces" while the state directory does
// not exist yet: the CLI holds the start lock while go-microvm removes
// "microvm" and recreates the boot root when it boots the VM, which would
// leave the identity of the root, or of its closest existing ancestor,
// behind, but never the state directory. No anchor (empty) when a symbolic
// link moves the export out of the state directory, or nothing of the path
// exists.
func implicitAnchor(e workspaceShare, real string) (string, []string, error) {
	rel, err := filepath.Rel(e.state, e.share.HostPath)
	if err != nil {
		return "", nil, fmt.Errorf("locate the export %s in the state directory %s: %w", e.share.HostPath, e.state, err)
	}
	t, err := tracePath(e.state)
	if err != nil {
		return "", nil, fmt.Errorf("resolve the state directory of workspace %q: %w", e.workspace, err)
	}
	below := strings.Split(rel, string(filepath.Separator))
	if real != filepath.Join(append([]string{t.real}, below...)...) {
		return "", nil, nil
	}
	if _, err := os.Stat(t.real); err == nil {
		return t.real, below, nil
	}
	parent := filepath.Dir(t.real)
	if _, err := os.Stat(parent); err != nil || parent == t.real {
		return "", nil, nil
	}
	return parent, append([]string{filepath.Base(t.real)}, below...), nil
}

// holds reports whether the path p, free of symbolic links, lies in the root.
// Besides inDir it takes an implicit root by the names below its anchor (see
// covers), because the root is replaced when the VM boots and its identity,
// as writableRoots sampled it, then no longer leads to it.
func (r writableRoot) holds(p string) bool {
	if r.export.exactFile {
		return r.isFile(p)
	}
	return inDir(p, r.real, r.identity()) || r.covers(p)
}

// identity is the file info that tells the root from other directories. The
// sample of an implicit root is stale once the boot replaces the root: the file
// system may give its inode to a sibling created since, so the sample would
// match that sibling. The root is stat'ed again (nil while it is missing, so
// covers decides). An exact file is stat'ed again too, since a replaced file
// has another inode and the runner or the guest may have created it since.
// Other roots keep their sample.
func (r writableRoot) identity() fs.FileInfo {
	if r.anchor == "" && !r.export.exactFile {
		return r.info
	}
	info, err := os.Stat(r.real)
	if err != nil {
		return nil
	}
	return info
}

// insideOf reports whether the root lies in the directory dir, whose identity
// is info, or nil when dir is missing; see holds.
func (r writableRoot) insideOf(dir string, info fs.FileInfo) bool {
	return inDir(r.real, dir, info) || (info == nil && r.covers(dir))
}

// covers reports whether the path p lies in the implicit root or in a
// directory below its anchor that does not exist yet, so it may be the root
// once the VM boots. It walks p down from the anchor, as spelled in p, along
// the names that lead to the root. A component of p that is missing counts as
// the root, whatever its spelling: the names of a missing path carry no
// identity to compare on a case-insensitive file system, and the kernel's
// folding is not that of strings.EqualFold. A component that exists must be
// the directory of the root at that level, compared by identity as the file
// system has it now. An existing directory beside it, such as "home" in the
// state directory, does not count. The scope is private VM state; roots that
// are not implicit and paths that cannot lie in one keep the exact comparison.
// Nothing lies below an exact file.
func (r writableRoot) covers(p string) bool {
	c, rest, ok := r.belowAnchor(p)
	if !ok || (r.export.exactFile && len(rest) > len(r.below)) {
		return false
	}
	for i := range r.below {
		if i == len(rest) {
			return false // p is the anchor or above the root
		}
		cur, err := os.Stat(filepath.Join(c, filepath.Join(rest[:i+1]...)))
		if err != nil {
			return true
		}
		if !r.sameLevel(cur, i) {
			return false
		}
	}
	return true
}

// belowAnchor returns the closest ancestor of p, or p itself, that is the
// anchor of the implicit root, with the names that lead from it to p. It
// reports false for a root without anchor and a path outside the anchor.
func (r writableRoot) belowAnchor(p string) (string, []string, bool) {
	if r.anchor == "" {
		return "", nil, false
	}
	anchor, err := os.Stat(r.anchor)
	if err != nil {
		return "", nil, false
	}
	var rest []string
	c := p
	for {
		if info, err := os.Stat(c); err == nil && os.SameFile(info, anchor) {
			return c, rest, true
		}
		parent := filepath.Dir(c)
		if parent == c {
			return "", nil, false
		}
		rest = append([]string{filepath.Base(c)}, rest...)
		c = parent
	}
}

// sameLevel reports whether cur is the directory of the root at level i of
// the names below its anchor, as the file system has it now.
func (r writableRoot) sameLevel(cur fs.FileInfo, i int) bool {
	level, err := os.Stat(filepath.Join(r.anchor, filepath.Join(r.below[:i+1]...)))
	return err == nil && os.SameFile(cur, level)
}

// isFile reports whether the path p, free of symbolic links, is the exact
// file of the root: its path, or another name of its inode, which covers hard
// links and the other spellings of a case-insensitive file system. Only the
// file counts; its parent directory and its siblings do not. While the file
// is missing, an implicit file below the state directory is also taken for
// the path p when p could be its spelling (mayBeFile), because go-microvm or
// the runner creates it later.
func (r writableRoot) isFile(p string) bool {
	if p == r.real {
		return true
	}
	if info := r.identity(); info != nil {
		pi, err := os.Stat(p)
		return err == nil && os.SameFile(pi, info)
	}
	return r.mayBeFile(p)
}

// mayBeFile reports whether the path p, which has the depth of the missing
// implicit exact file below the anchor, could become that file. The
// directories of p that exist must be those of the file at their level. A
// missing directory counts whatever its spelling, as in covers. The name of
// the file itself is compared, because a sibling that differs in more than
// case or normalization is no alias: names of ASCII letters fold exactly; a
// non-ASCII name may be an alias, so it counts.
func (r writableRoot) mayBeFile(p string) bool {
	c, rest, ok := r.belowAnchor(p)
	if !ok || len(rest) != len(r.below) {
		return false
	}
	last := len(r.below) - 1
	for i := range last {
		cur, err := os.Stat(filepath.Join(c, filepath.Join(rest[:i+1]...)))
		if err != nil {
			break
		}
		if !r.sameLevel(cur, i) {
			return false
		}
	}
	// The file is missing, so a name that exists in the directory is another file.
	if _, err := os.Lstat(p); err == nil {
		return false
	}
	return mayAlias(rest[last], r.below[last])
}

// mayAlias reports whether the names a and b may be the same entry of a
// case-insensitive file system.
func mayAlias(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	return !isASCII(a) || !isASCII(b)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// maxContextScanEntries bounds the entries checkBuildInputs walks in one
// build context, like maxGitScanDirs bounds the Git scan.
const maxContextScanEntries = 500_000

// checkBuildInputs rejects the build inputs of workspace owner that a
// read-write export in exports lets a guest change: an input that lies in
// the export, a build context that contains it, an input whose path runs
// through a symbolic link inside it, and a Dockerfile or a file in a build
// context with other hard links on the device of an export, whose other
// names it may hold. Read-only shares are allowed. Paths are resolved as the
// kernel resolves them when the build opens them, and a missing input by the
// path it would have, so the guest cannot create it later. An input or
// export that cannot be resolved fails the check. The error lists every
// conflict.
func checkBuildInputs(owner string, inputs []buildInput, exports []workspaceShare) error {
	roots, err := writableRoots(exports)
	if err != nil || len(roots) == 0 {
		return err
	}
	// A hard link names a file on one device only.
	// A directory export holds other names of any file with other hard links
	// on its device, so a hard link names a file on one device only. An exact
	// file exposes nothing but its own inode: its other hard links are the
	// aliases, and other linked files on the device stay out of reach.
	var dirs []writableRoot
	var exact []fs.FileInfo
	for _, r := range roots {
		if !r.export.exactFile {
			dirs = append(dirs, r)
		} else if info := r.identity(); info != nil {
			exact = append(exact, info)
		}
	}
	exposedLink := func(info fs.FileInfo) bool {
		if slices.ContainsFunc(exact, func(e fs.FileInfo) bool { return os.SameFile(e, info) }) {
			return true
		}
		if !hardLinked(info) {
			return false
		}
		dev, ok := fileDevice(info)
		return !ok || slices.ContainsFunc(dirs, func(r writableRoot) bool { return !r.hasDev || r.dev == dev })
	}
	var errs []error
	for _, in := range inputs {
		name := fmt.Sprintf("%s %s of workspace %q", in.kind, in.path, owner)
		t, err := tracePath(in.path)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		var info fs.FileInfo
		if i, err := os.Stat(t.real); err == nil {
			info = i
		}
		conflicts := len(errs)
		for _, r := range roots {
			switch {
			case r.holds(t.real):
				errs = append(errs, fmt.Errorf("%s lies in the read-write share %s of workspace %q", name, r.export.share.HostPath, r.export.workspace))
			case in.dir && r.insideOf(t.real, info):
				errs = append(errs, fmt.Errorf("%s contains the read-write share %s of workspace %q", name, r.export.share.HostPath, r.export.workspace))
			}
		}
		if len(errs) == conflicts {
			if err := throughShare(name, t, roots); err != nil {
				errs = append(errs, err)
			}
		}
		switch {
		case len(errs) > conflicts:
			// Walking a context that is shared already would only repeat it.
		case in.dir:
			linked, err := contextHardLink(t.real, maxContextScanEntries, exposedLink)
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
			case linked != "":
				errs = append(errs, fmt.Errorf("%s: %q has other hard links, which a read-write share can expose; give it a file of its own", name, linked))
			}
		case info != nil && info.Mode().IsRegular() && exposedLink(info):
			errs = append(errs, fmt.Errorf("%s has other hard links, which a read-write share can expose; give it a file of its own", name))
		}
	}
	return errors.Join(errs...)
}

// writableRoots resolves the read-write exports among exports.
func writableRoots(exports []workspaceShare) ([]writableRoot, error) {
	var roots []writableRoot
	for _, e := range exports {
		if e.share.ReadOnly {
			continue
		}
		t, err := tracePath(e.share.HostPath)
		if err != nil {
			return nil, fmt.Errorf("resolve the read-write share %s of workspace %q: %w", e.share.HostPath, e.workspace, err)
		}
		r, err := newWritableRoot(e, t)
		if err != nil {
			return nil, err
		}
		roots = append(roots, r)
	}
	return roots, nil
}

// newWritableRoot returns the read-write export e as a root, t being the
// trace of its path.
func newWritableRoot(e workspaceShare, t pathTrace) (writableRoot, error) {
	r := writableRoot{export: e, real: t.real}
	if info, err := os.Stat(t.real); err == nil {
		r.info = info
	}
	if info := existingAncestor(t.real); info != nil {
		r.dev, r.hasDev = fileDevice(info)
	}
	if e.state != "" {
		var err error
		if r.anchor, r.below, err = implicitAnchor(e, t.real); err != nil {
			return writableRoot{}, err
		}
	}
	return r, nil
}

// throughShare rejects the path t of name when it runs through a symbolic
// link or a detour in a directory one of roots lets a guest write: the guest
// can repoint the link or replace the directory with one, and the path then
// leads elsewhere.
func throughShare(name string, t pathTrace, roots []writableRoot) error {
	in := func(p string) (writableRoot, bool) {
		i := slices.IndexFunc(roots, func(r writableRoot) bool { return r.holds(filepath.Dir(p)) })
		if i < 0 {
			return writableRoot{}, false
		}
		return roots[i], true
	}
	for _, link := range t.links {
		if r, ok := in(link); ok {
			return fmt.Errorf("%s runs through the symbolic link %q inside the read-write share %s of workspace %q", name, link, r.export.share.HostPath, r.export.workspace)
		}
	}
	for _, d := range t.detours {
		if r, ok := in(d); ok {
			return fmt.Errorf("%s runs through %q inside the read-write share %s of workspace %q, which the guest can replace with a symbolic link", name, d, r.export.share.HostPath, r.export.workspace)
		}
	}
	return nil
}

// checkExportPaths rejects a read-write export in exports whose path runs
// through a symbolic link or a detour that a read-write export of another
// workspace in others lets its guest change, or whose parent directory lies
// in such an export; the same root is fine. The runner keeps what it
// exported at boot, but the checks resolve the path again, so they would
// look at the wrong directory. checkNestedShares covers the shares of one
// workspace.
func checkExportPaths(exports, others []workspaceShare) error {
	var errs []error
	for _, e := range exports {
		if e.share.ReadOnly {
			continue
		}
		t, err := tracePath(e.share.HostPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolve the read-write share %s of workspace %q: %w", e.share.HostPath, e.workspace, err))
			continue
		}
		foreign := slices.DeleteFunc(slices.Clone(others), func(o workspaceShare) bool { return o.workspace == e.workspace })
		roots, err := writableRoots(foreign)
		if err != nil {
			return err
		}
		name := fmt.Sprintf("the read-write share %s of workspace %q", e.share.HostPath, e.workspace)
		if err := throughShare(name, t, roots); err != nil {
			errs = append(errs, err)
			continue
		}
		// The other workspace can rename the nested directory because it
		// has write access to its parent, even when neither path uses links.
		parent := filepath.Dir(t.real)
		if i := slices.IndexFunc(roots, func(r writableRoot) bool { return parent != t.real && r.holds(parent) }); i >= 0 {
			r := roots[i]
			errs = append(errs, fmt.Errorf("%s lies in the read-write share %s of workspace %q and can be moved by that workspace", name, r.export.share.HostPath, r.export.workspace))
		}
	}
	return errors.Join(errs...)
}

// contextHardLink returns the first regular file under dir for which linked
// reports other hard links that a read-write share could expose. Their
// other names may lie anywhere on the device, so a file the build sends can
// change through a share that does not contain it. A missing dir has no
// files; walking more than limit entries fails, so the check does not pass
// on a tree it did not finish.
func contextHardLink(dir string, limit int, linked func(fs.FileInfo) bool) (string, error) {
	var found string
	entries := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipAll
			}
			return err
		}
		if p == dir {
			return nil
		}
		if entries++; entries > limit {
			return fmt.Errorf("more than %d entries to check for hard links; use a smaller build_context", limit)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if linked(info) {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("check %s for hard links: %w", dir, err)
	}
	return found, nil
}

// stateShareRemedy follows a read-write share that overlaps VM state.
const stateShareRemedy = "keep read-write shares out of the jailoc VM state: share a directory outside it, or mount it read-only; a running workspace that shares it must be stopped with `jailoc down <workspace>` and started again with the corrected paths or mounts"

// sharePathRemedy follows a read-write share whose path lies in or runs
// through a read-write share of another workspace or builder VM.
const sharePathRemedy = "keep the read-write shares of different workspaces apart: share directories that do not lie in or run through another workspace's read-write share, mount one of them read-only, or stop the other workspace with `jailoc down <workspace>` before starting this one"

// admissionRemedy is the advice that follows an admission refusal: one line
// for each kind of conflict that refused it. stateErr is the refusal of
// checkStateShares, inputsErr that of the build input checks and pathErr
// that of checkExportPaths, each nil when its checks passed.
func admissionRemedy(stateErr, inputsErr, pathErr error) string {
	var remedies []string
	if stateErr != nil {
		remedies = append(remedies, stateShareRemedy)
	}
	if inputsErr != nil {
		remedies = append(remedies, buildInputsRemedy)
	}
	if pathErr != nil {
		remedies = append(remedies, sharePathRemedy)
	}
	return strings.Join(remedies, "\n")
}

// stateRoot is a directory of trusted VM state with its real path.
type stateRoot struct {
	spelled string // the path as given, the key of its trace
	real    string
	info    fs.FileInfo // nil while the directory does not exist
}

// vmStateDirs returns the directories that hold the state of the VMs under
// root as spelled: the root itself, the shared builder, and every entry of
// the workspaces directory with its isolated builder. A symbolic link to a
// directory counts too, since a start follows it (isStateDirEntry).
func vmStateDirs(root string) ([]string, error) {
	workspaces := filepath.Join(root, "workspaces")
	dirs := []string{root, workspaces, sharedBuilderDir(root)}
	entries, err := os.ReadDir(workspaces)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list workspace VMs: %w", err)
	}
	for _, e := range entries {
		isState, err := isStateDirEntry(workspaces, e)
		if err != nil {
			return nil, err
		}
		if isState {
			state := filepath.Join(workspaces, e.Name())
			dirs = append(dirs, state, isolatedBuilderDir(state))
		}
	}
	return dirs, nil
}

// tracedShare is a read-write export with the trace of its path.
type tracedShare struct {
	e workspaceShare
	t pathTrace
}

// checkStateShares rejects the read-write user shares in exports, and in the
// exports of the VMs in live, that lie in or contain the state of a VM: the
// VM root with everything below it, the state directory stateDir of the VM
// being admitted and every state directory under root (vmStateDirs), each at
// its real path, so a symbolic link that moves a state directory out of the
// root is followed. User shares are the exports without a state directory;
// through such a share the guest could change keys, specs, records or boot
// roots. An internal export, which jailoc creates below its own state
// directory, is not a user share and is accepted at its expected location,
// but not when a link redirects it onto another path. A symbolic link or
// detour on the path of a state directory that lies in a read-write export of
// any VM, user or internal, the VM being admitted included, is refused too: the
// guest can replace it (throughShare). Paths resolve as in
// checkBuildInputs, a missing descendant by the path it would have, and one
// that cannot be resolved fails the check. Read-only shares are allowed.
// Limits: a state directory that a symbolic link moved is known only while
// that link lies under root, and a share that overlaps state and runs in a VM
// started before this check keeps being refused until that VM is stopped and
// started again with the corrected mounts.
func checkStateShares(root, stateDir string, exports []workspaceShare, live []liveWorkspace) error {
	states, err := vmStateDirs(root)
	if err != nil {
		return err
	}
	states = append(states, stateDir)
	traces := make(map[string]pathTrace, len(states))
	trusted := make([]stateRoot, 0, len(states))
	var errs []error
	for _, s := range states {
		if _, ok := traces[s]; ok {
			continue
		}
		t, err := tracePath(s)
		if err != nil {
			return fmt.Errorf("resolve the VM state directory %s: %w", s, err)
		}
		traces[s] = t
		trusted = append(trusted, stateRoot{spelled: s, real: t.real})
		r := &trusted[len(trusted)-1]
		if info, err := os.Stat(t.real); err == nil {
			r.info = info
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("stat VM state directory %s: %w", s, err)
		}
	}
	all := slices.Clone(exports)
	for _, l := range live {
		all = append(all, l.exports...)
	}
	var writable []tracedShare
	var roots []writableRoot
	for _, e := range all {
		if e.share.ReadOnly {
			continue
		}
		t, err := tracePath(e.share.HostPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolve the read-write share %s of workspace %q: %w", e.share.HostPath, e.workspace, err))
			continue
		}
		r, err := newWritableRoot(e, t)
		if err != nil {
			return err
		}
		writable = append(writable, tracedShare{e, t})
		roots = append(roots, r)
	}
	// A state path component that a read-write export lets a guest change
	// can be replaced, whichever VM the export belongs to: the state
	// directories then lead elsewhere than the checks below resolved.
	for _, r := range trusted {
		if err := throughShare("the VM state directory "+r.spelled, traces[r.spelled], roots); err != nil {
			errs = append(errs, err)
		}
	}
	for _, w := range writable {
		e, t := w.e, w.t
		if e.state != "" {
			own, ok := traces[e.state]
			if !ok {
				if own, err = tracePath(e.state); err != nil {
					return fmt.Errorf("resolve the VM state directory %s: %w", e.state, err)
				}
			}
			rel, err := filepath.Rel(e.state, e.share.HostPath)
			if err != nil || rel == "." || !filepath.IsLocal(rel) || t.real != filepath.Join(own.real, rel) {
				errs = append(errs, fmt.Errorf("the internal writable path %s of workspace %q was redirected from trusted VM state", e.share.HostPath, e.workspace))
			}
			continue
		}
		var shareInfo fs.FileInfo
		if info, err := os.Stat(t.real); err == nil {
			shareInfo = info
		} else if !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("stat read-write share %s: %w", e.share.HostPath, err))
			continue
		}
		for _, r := range trusted {
			switch {
			case inDir(t.real, r.real, r.info):
				errs = append(errs, fmt.Errorf("the read-write share %s of workspace %q overlaps the VM state directory %s: it lies in it", e.share.HostPath, e.workspace, r.real))
			case inDir(r.real, t.real, shareInfo):
				errs = append(errs, fmt.Errorf("the read-write share %s of workspace %q overlaps the VM state directory %s: it contains it", e.share.HostPath, e.workspace, r.real))
			default:
				continue
			}
			break
		}
	}
	return errors.Join(errs...)
}

// buildInputsRemedy follows a build input conflict.
const buildInputsRemedy = "keep build inputs out of read-write shares: share directories without them, mount them read-only, or use a prebuilt image"

// admitVM checks under the admission lock that the VM of ws may start with
// shares (checkVMAdmission) and records its shares, runner files and build
// inputs, so the
// checks of other workspaces see them while it builds, boots and runs. It
// returns the start lock of ws, which marks the record as current, held until
// the caller closes it; a second start of ws fails. The detached supervisor
// inherits the lock (startSupervisor) and keeps it until the VM is ready.
func admitVM(ctx context.Context, cfg *config.Config, ws *workspace.Resolved, shares []vm.Share) (startLock *os.File, err error) {
	stateDir := vmStateDir(ws.Name)
	err = withAdmissionLock(ctx, func() error {
		lock, err := holdStartLock(stateDir, ws.Name)
		if err != nil {
			return err
		}
		// The final spec does not exist yet, so the runner files are the
		// planned ones; they stay the reservation until the VM runs.
		files := plannedRunnerFiles(ws, shares)
		if err := checkVMAdmission(cfg, ws, shares, files, vmRootDir()); err != nil {
			_ = lock.Close()
			return err
		}
		inputs, err := effectiveBuildInputs(cfg, ws)
		if err == nil {
			err = writeAdmission(stateDir, shares, files, inputs)
		}
		if err != nil {
			_ = lock.Close()
			return err
		}
		startLock = lock
		return nil
	})
	return startLock, err
}

// checkVMAdmission rejects starting the VM of ws with shares and runner files
// writableFiles (vm.RunnerWritableFiles) under root while
// the supervisor or the runner of an earlier VM of ws is alive
// (checkEarlierVMGone), when a read-write user share overlaps trusted VM state
// (checkStateShares), and when a read-write export exposes build inputs:
// those of ws, to its exports or to those of a workspace VM or image builder
// VM running or starting under root (checkBuildAdmission), or those of another
// configured or starting workspace to its exports (checkShareExposure).
func checkVMAdmission(cfg *config.Config, ws *workspace.Resolved, shares []vm.Share, writableFiles []string, root string) error {
	stateDir := filepath.Join(root, "workspaces", ws.Name)
	if err := checkEarlierVMGone(stateDir); err != nil {
		return fmt.Errorf("workspace %q: %w", ws.Name, err)
	}
	live, err := liveWorkspaces(root, ws.Name)
	if err != nil {
		return fmt.Errorf("workspace %q: %w", ws.Name, err)
	}
	exports := workspaceExports(ws.Name, stateDir, shares, writableFiles)
	stateErr := checkStateShares(root, stateDir, exports, live)
	exposureErr, pathErr := checkLiveExports(cfg, exports, ws.Name, live)
	inputsErr := errors.Join(checkBuildAdmission(cfg, ws, exports, live), exposureErr)
	if err := errors.Join(stateErr, inputsErr, pathErr); err != nil {
		return fmt.Errorf("workspace %q: %w\n%s", ws.Name, err, admissionRemedy(stateErr, inputsErr, pathErr))
	}
	return nil
}

// checkLiveExports returns the refusals of the read-write exports that expose
// the build inputs of a workspace other than skip (checkShareExposure) and of
// those whose paths run through a read-write export of a workspace or builder
// in live, or the other way round (checkExportPaths).
func checkLiveExports(cfg *config.Config, exports []workspaceShare, skip string, live []liveWorkspace) (exposureErr, pathErr error) {
	var liveExports []workspaceShare
	for _, l := range live {
		liveExports = append(liveExports, l.exports...)
	}
	return checkShareExposure(cfg, exports, skip, live), errors.Join(
		checkExportPaths(exports, liveExports),
		checkExportPaths(liveExports, exports),
	)
}

// reserveBuilder takes the start lock of the image builder VM of spec, which
// ws builds with, and admits it: no earlier VM may still run in its state
// directory (checkEarlierVMGone), and its exports (builderExports, from the
// runner files of spec) must not expose the build inputs of any workspace
// (checkBuilderAdmission). Only then does it record them in the admission
// record of the builder, so the checks of workspaces and other builders see
// them while the builder boots and runs. The caller holds the admission
// lock and the broad builder lock, and hands the returned start lock to
// startSupervisor; a refused reservation leaves every record as it was.
func reserveBuilder(cfg *config.Config, ws *workspace.Resolved, spec vm.Spec, label, root string) (*os.File, error) {
	lock, err := holdStartLock(spec.StateDir, label)
	if err != nil {
		return nil, err
	}
	files := vm.RunnerWritableFiles(spec)
	if err = checkBuilderAdmission(cfg, ws, spec, files, label, root); err == nil {
		err = writeAdmission(spec.StateDir, spec.Shares, files, nil)
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// checkBuilderAdmission rejects starting the image builder VM of spec, called
// label, under root while an earlier VM of that builder is alive (its
// supervisor or runner: a live builder is refused, never replaced or reused,
// since only the builder lock of the build that started it would stop it), and
// when its read-write exports, which are those of builderExports for shares
// and runner files writableFiles, overlap trusted VM state (checkStateShares)
// or expose a build input: those of ws as the
// build reads them and as its start reserved them, and those of every other
// configured, running or starting workspace (checkShareExposure), or when
// their paths run through an export of a live VM or the other way round
// (checkExportPaths). The VMs it checks against are all workspaces, ws
// included, and all builders but the one in spec.StateDir, which the caller
// holds the start lock of.
func checkBuilderAdmission(cfg *config.Config, ws *workspace.Resolved, spec vm.Spec, writableFiles []string, label, root string) error {
	if err := checkEarlierVMGone(spec.StateDir); err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	live, err := liveVMs(root, "", spec.StateDir)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	exports := builderExports(label, spec.StateDir, spec.Shares, writableFiles)
	stateErr := checkStateShares(root, spec.StateDir, exports, live)
	inputs, err := effectiveBuildInputs(cfg, ws)
	if err != nil {
		return fmt.Errorf("%s: %w", label, errors.Join(stateErr, err))
	}
	inputsErr, pathErr := checkLiveExports(cfg, exports, "", withInputs(live, ws.Name, inputs))
	if err := errors.Join(stateErr, inputsErr, pathErr); err != nil {
		return fmt.Errorf("%s: %w\n%s", label, err, admissionRemedy(stateErr, inputsErr, pathErr))
	}
	return nil
}

// withInputs returns live with inputs added to the build inputs of workspace
// name, which is added when it is not in live.
func withInputs(live []liveWorkspace, name string, inputs []buildInput) []liveWorkspace {
	live = slices.Clone(live)
	i := slices.IndexFunc(live, func(l liveWorkspace) bool { return l.name == name })
	if i < 0 {
		return append(live, liveWorkspace{name: name, inputs: inputs})
	}
	live[i].inputs = slices.Clone(live[i].inputs)
	for _, in := range inputs {
		if !slices.Contains(live[i].inputs, in) {
			live[i].inputs = append(live[i].inputs, in)
		}
	}
	return live
}

// warnBuildInputExposure warns on w when the read-write exports of the
// running VM of workspace name under root, as its running spec has them
// (shares and runner files), expose the build inputs of a
// configured or starting workspace, itself included. Shares change only on
// restart, so a reload can only report it; checkVMAdmission refuses the
// builds and starts.
func warnBuildInputExposure(w io.Writer, cfg *config.Config, name string, running vm.Spec, root string) {
	if cfg == nil {
		return
	}
	warn := color.New(color.FgYellow)
	live, err := liveWorkspaces(root, name)
	if err != nil {
		_, _ = warn.Fprintf(w, "WARNING: workspace %q: check the build inputs its shares expose: %v\n", name, err)
		return
	}
	exports := workspaceExports(name, filepath.Join(root, "workspaces", name), running.Shares, vm.RunnerWritableFiles(running))
	if err := checkShareExposure(cfg, exports, "", live); err != nil {
		_, _ = warn.Fprintf(w, "WARNING: workspace %q: %v\nthe running VM keeps these shares, and the builds that read them are refused, until you change its paths or mounts and run `jailoc restart %s`; check the exposed files before the next build\n", name, err, name)
	}
}

// checkBuildAdmission rejects building the image of ws when a read-write
// export exposes its build inputs: one of exports, which the VM of ws will
// have, or an export of another workspace in live. A build reads its inputs
// while it runs, so they must be out of reach of every guest.
func checkBuildAdmission(cfg *config.Config, ws *workspace.Resolved, exports []workspaceShare, live []liveWorkspace) error {
	inputs, err := effectiveBuildInputs(cfg, ws)
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		return nil
	}
	all := slices.Clone(exports)
	for _, l := range live {
		all = append(all, l.exports...)
	}
	err = checkBuildInputs(ws.Name, inputs, all)
	if err != nil && len(live) > 0 {
		return fmt.Errorf("%w\nstop a running workspace that shares them with `jailoc down <workspace>`", err)
	}
	return err
}

// checkShareExposure rejects the read-write exports that expose the build
// inputs of a workspace other than skip: one configured in cfg or one in
// live, which may come from another configuration. A guest could change them
// while its VM runs, and the next build of that workspace would read the
// change.
func checkShareExposure(cfg *config.Config, exports []workspaceShare, skip string, live []liveWorkspace) error {
	owners := map[string][]buildInput{}
	for name := range cfg.Workspaces {
		if name == skip {
			continue
		}
		inputs, err := configuredBuildInputs(cfg, name)
		if err != nil {
			return fmt.Errorf("workspace %q: %w", name, err)
		}
		owners[name] = inputs
	}
	for _, l := range live {
		if l.name == skip {
			continue
		}
		for _, in := range l.inputs {
			if !slices.Contains(owners[l.name], in) {
				owners[l.name] = append(owners[l.name], in)
			}
		}
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(owners)) {
		if err := checkBuildInputs(name, owners[name], exports); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// configuredBuildInputs is effectiveBuildInputs for workspace name as the
// configuration sets it, without resolving the rest of the workspace.
func configuredBuildInputs(cfg *config.Config, name string) ([]buildInput, error) {
	c := cfg.Workspaces[name]
	ws := workspace.Resolved{Name: name, Image: c.Image, Dockerfile: c.Dockerfile}
	if c.BuildContext != "" {
		expanded, err := config.ExpandPath(c.BuildContext)
		if err != nil {
			return nil, fmt.Errorf("expand build_context %q: %w", c.BuildContext, err)
		}
		if ws.BuildContext, err = filepath.Abs(expanded); err != nil {
			return nil, fmt.Errorf("resolve build_context %q: %w", expanded, err)
		}
	}
	return effectiveBuildInputs(cfg, &ws)
}

// liveWorkspace is a workspace whose VM runs or is being started, with what
// it exports and the build inputs its start recorded.
type liveWorkspace struct {
	name    string
	exports []workspaceShare
	inputs  []buildInput
}

// isStateDirEntry reports whether entry e of the workspaces directory dir is
// a workspace state directory. Startup and spec writes follow a symbolic
// link there, so a link to a directory counts and so does the VM behind it;
// other entries, such as lock files, do not. A link that cannot be resolved
// fails the call: its target could hold a live VM.
func isStateDirEntry(dir string, e fs.DirEntry) (bool, error) {
	if e.IsDir() {
		return true, nil
	}
	if e.Type()&fs.ModeSymlink == 0 {
		return false, nil
	}
	path := filepath.Join(dir, e.Name())
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("resolve workspace state link %q: %w", path, err)
	}
	return info.IsDir(), nil
}

// liveWorkspaces returns the VMs under root, except workspace except, that
// run (their supervisor or their runner is alive) or that a jailoc process is
// starting (it holds the start lock): the workspaces and the image builders,
// the shared one and the isolated one of every workspace, that of except
// included (liveVMs). A state, spec or record that cannot be read fails the
// call: that VM could share anything.
func liveWorkspaces(root, except string) ([]liveWorkspace, error) {
	return liveVMs(root, except, "")
}

// liveVMs is liveWorkspaces that also leaves out the image builder in state
// directory exceptBuilder, as the caller names it, when the caller holds its
// start lock and checks its own start. It leaves out no other builder, and not
// the builder of workspace except.
func liveVMs(root, except, exceptBuilder string) ([]liveWorkspace, error) {
	dir := filepath.Join(root, "workspaces")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list workspace VMs: %w", err)
	}
	var live []liveWorkspace
	probe := func(name, what, stateDir, remedy string, exportsOf func(string, string, []vm.Share, []string) []workspaceShare) error {
		l, ok, err := liveVM(name, what, stateDir, remedy, exportsOf)
		if ok {
			live = append(live, l)
		}
		return err
	}
	probeBuilder := func(workspace, stateDir string) error {
		if stateDir == exceptBuilder {
			return nil
		}
		label := builderLabel(workspace)
		return probe(label, label, stateDir, "", builderExports)
	}
	for _, e := range entries {
		isState, err := isStateDirEntry(dir, e)
		excepted := e.Name() == except
		switch {
		case excepted && (err != nil || !isState):
			// Nothing resolves below a link that does not, so no builder
			// lives there either.
			continue
		case err != nil:
			return nil, err
		case !isState:
			continue
		}
		name, stateDir := e.Name(), filepath.Join(dir, e.Name())
		if !excepted {
			remedy := fmt.Sprintf("stop it with `jailoc down %s`, then start it again with `jailoc up %s`", name, name)
			if err := probe(name, fmt.Sprintf("workspace %q", name), stateDir, remedy, workspaceExports); err != nil {
				return nil, err
			}
		}
		if err := probeBuilder(name, isolatedBuilderDir(stateDir)); err != nil {
			return nil, err
		}
	}
	if err := probeBuilder("", sharedBuilderDir(root)); err != nil {
		return nil, err
	}
	return live, nil
}

// liveVM returns the VM in stateDir, called name and described as what in
// errors, when it runs or a jailoc process is starting it, with exportsOf its
// shares and runner files: those of its spec while it runs, else those of the
// admission record of the start. A VM that runs went through admitVM, which
// records its build inputs before the supervisor takes over the start lock, so
// a running VM without a record fails the call, naming remedy as the way out:
// its inputs are unknown and no check can vouch for them. An empty remedy
// leaves the record optional, for the image builders, whose inputs are none.
func liveVM(name, what, stateDir, remedy string, exportsOf func(name, stateDir string, shares []vm.Share, writableFiles []string) []workspaceShare) (liveWorkspace, bool, error) {
	// The lock first: the supervisor keeps it until its state is ready,
	// so a start that is not holding it any more is visible as running.
	starting, err := startLockHeld(stateDir)
	if err != nil {
		return liveWorkspace{}, false, fmt.Errorf("%s: %w", what, err)
	}
	running, err := vmAlive(stateDir)
	if err != nil {
		return liveWorkspace{}, false, fmt.Errorf("%s: %w", what, err)
	}
	if !running && !starting {
		return liveWorkspace{}, false, nil
	}
	l := liveWorkspace{name: name}
	if running {
		spec, err := vm.ReadSpec(stateDir)
		if err != nil {
			return liveWorkspace{}, false, fmt.Errorf("read VM spec of running %s: %w", what, err)
		}
		l.exports = exportsOf(name, stateDir, spec.Shares, vm.RunnerWritableFiles(*spec))
	}
	rec, err := readAdmission(stateDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if running && remedy != "" {
			return liveWorkspace{}, false, fmt.Errorf("%s: the running VM has no admission record, so the shares and build inputs it was admitted with are unknown; %s", what, remedy)
		}
		// A start that has not reached the admission lock yet has no
		// record; it checks the VMs here once it does.
	case err != nil:
		return liveWorkspace{}, false, fmt.Errorf("%s: %w", what, err)
	default:
		if !running {
			l.exports = exportsOf(name, stateDir, rec.Shares, rec.WritableFiles)
		}
		for _, in := range rec.Inputs {
			l.inputs = append(l.inputs, buildInput{kind: in.Kind, path: in.Path, dir: in.Dir})
		}
	}
	return l, true, nil
}

// checkEarlierVMGone refuses a start while the supervisor or the runner of
// the earlier VM in stateDir is alive (vmAlive). A runner can outlive its
// supervisor and keeps serving its shares, so no check of the new start can
// vouch for them. `jailoc down` stops only a ready VM whose supervisor is
// alive, and a purge refuses while any process runs, so neither ends it.
func checkEarlierVMGone(stateDir string) error {
	alive, err := vmAlive(stateDir)
	if err != nil {
		return fmt.Errorf("check the earlier VM: %w", err)
	}
	if alive {
		return fmt.Errorf("the earlier VM still runs: its supervisor or runner process is alive; wait until it exits, or identify the processes recorded under %s with the host process tools and stop them, then start again (`jailoc down` does not stop a VM that is not ready or has lost its supervisor, and a purge refuses while it runs)", stateDir)
	}
	return nil
}

// lockPurge takes the start lock of workspace name before its state in
// stateDir is deleted, so a start that builds, boots or runs keeps the
// record the checks of other workspaces read.
func lockPurge(stateDir, name string) (release func(), err error) {
	lock, err := holdStartLock(stateDir, name)
	if err != nil {
		return nil, fmt.Errorf("purge workspace %q: %w", name, err)
	}
	return func() { _ = lock.Close() }, nil
}

// checkVMGone fails while the supervisor or the runner of the VM of
// workspace name in stateDir is alive: a runner serves its shares, and
// purging the state would hide them from the checks of other workspaces.
func checkVMGone(stateDir, name string) error {
	alive, err := vmAlive(stateDir)
	if err != nil {
		return fmt.Errorf("workspace %q: %w", name, err)
	}
	if alive {
		return fmt.Errorf("the VM of workspace %q still runs; stop its processes before purging", name)
	}
	return nil
}

// vmAlive reports whether the supervisor or the runner of the VM in stateDir
// is alive. A runner can outlive its supervisor and keeps the shares. A
// recorded PID that now belongs to another process does not count.
func vmAlive(stateDir string) (bool, error) {
	st, err := vm.ReadState(stateDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, fmt.Errorf("read VM state: %w", err)
	default:
		alive, err := st.SupervisorAlive()
		if err != nil || alive {
			return alive, err
		}
	}
	return vm.RunnerAlive(stateDir)
}

// admissionFile in a VM state directory records the shares and build inputs
// that admitted its start.
const admissionFile = "admission.json"

// admissionRecord is what a start reserves: its shares, the exact files its
// runner will be able to write (WritableFiles, planned before the spec exists;
// absent in records of earlier jailoc versions) and its build inputs.
type admissionRecord struct {
	Shares        []vm.Share       `json:"shares"`
	WritableFiles []string         `json:"writable_files,omitempty"`
	Inputs        []admissionInput `json:"inputs"`
}

type admissionInput struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
	Dir  bool   `json:"dir,omitempty"`
}

// writeAdmission replaces the admission record in stateDir.
func writeAdmission(stateDir string, shares []vm.Share, writableFiles []string, inputs []buildInput) error {
	rec := admissionRecord{Shares: shares, WritableFiles: writableFiles, Inputs: make([]admissionInput, 0, len(inputs))}
	for _, in := range inputs {
		rec.Inputs = append(rec.Inputs, admissionInput{Kind: in.kind, Path: in.path, Dir: in.dir})
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode admission record: %w", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create VM state directory: %w", err)
	}
	tmp := filepath.Join(stateDir, admissionFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write admission record: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(stateDir, admissionFile)); err != nil {
		return fmt.Errorf("write admission record: %w", err)
	}
	return nil
}

// readAdmission reads the admission record in stateDir.
func readAdmission(stateDir string) (admissionRecord, error) {
	var rec admissionRecord
	data, err := os.ReadFile(filepath.Join(stateDir, admissionFile)) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return rec, fmt.Errorf("read admission record: %w", err)
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, fmt.Errorf("read admission record: %w", err)
	}
	return rec, nil
}

// startLockPath is the lock a jailoc process holds while it starts the VM in
// stateDir. It lives next to the state directory, like the reload lock.
func startLockPath(stateDir string) string { return stateDir + ".start.lock" }

// holdStartLock takes the start lock of workspace name without waiting. The
// lock lives as long as an open descriptor of the file does: release it only
// by closing the file, never with an explicit unlock, which would also drop
// the lock of a child that inherited the descriptor. Callers hold the
// admission lock, so startLockHeld never races with it.
func holdStartLock(stateDir, name string) (*os.File, error) {
	path := startLockPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create directory of the start lock of workspace %q: %w", name, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: jailoc-owned state path
	if err != nil {
		return nil, fmt.Errorf("open start lock of workspace %q: %w", name, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // G115: file descriptors fit in int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("workspace %q is being started by another jailoc process", name)
		}
		return nil, fmt.Errorf("take start lock of workspace %q: %w", name, err)
	}
	return f, nil
}

// startLockHeld reports whether a jailoc process holds the start lock of the
// VM in stateDir.
func startLockHeld(stateDir string) (bool, error) {
	f, err := os.Open(startLockPath(stateDir)) //nolint:gosec // G304: jailoc-owned state path
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open start lock: %w", err)
	}
	defer func() { _ = f.Close() }()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) //nolint:gosec // G115: file descriptors fit in int
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN):
		return true, nil
	default:
		return false, fmt.Errorf("check start lock: %w", err)
	}
}
