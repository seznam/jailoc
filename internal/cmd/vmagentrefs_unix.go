//go:build darwin || linux

package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/tailscale/hujson"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
)

// maxReferencedFiles caps the files that the references of the agent
// configuration add to import_agent_config.
const maxReferencedFiles = 256

// maxGlobVisits caps the directory entries that one instructions glob visits.
const maxGlobVisits = 10000

// maxImportHops is how deep jailoc follows imports in imported files: Claude
// Code follows four hops.
const maxImportHops = 4

// referenceDenied are paths under the home directory, and the directories
// whose files, that a reference never copies: credentials of SSH, GnuPG,
// cloud and container tools, Git and the agents.
var referenceDenied = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".config/gcloud", ".docker", ".kube", ".config/gh",
	".git-credentials", ".config/git/credentials", ".netrc",
	".claude.json", ".claude/.credentials.json", ".copilot/config.json",
	".local/share/opencode/auth.json", ".config/opencode/service.json", ".pi/agent/auth.json",
	".freehand/auth.json", ".freehand/copilot-sdk",
	".vibe/.env", ".vibe/oidc_tokens.json", ".vibe/mcp_oauth_tokens.json",
}

// referenceStateDirs are the jailoc directories under the home directory
// that a reference never copies from: the configuration, the VM state with
// its keys and the proxy CA key. They are compared by path and by directory
// identity, not by the identity of their files, since the VM state holds
// too many files to list at every start.
var referenceStateDirs = []string{".config/jailoc", ".cache/jailoc-vm", ".local/share/jailoc"}

// omoPromptRoots are the directories, relative to the home directory, from
// which OmO reads file:// prompts of its user configuration.
var omoPromptRoots = []string{".omo", ".config/opencode", ".config/oh-my-openagent", ".opencode"}

// referenceCollector gathers the files that the agent configuration names.
type referenceCollector struct {
	h        agent.Harness
	home     string
	realHome string
	shares   []vm.Share
	// configured are the guest paths of the snapshots the workspace
	// configures; the guest gets them instead of the host configuration.
	configured []string
	// taken are the guest destinations already copied.
	taken map[string]bool
	// read maps the files whose references were read to the fewest import
	// hops they were read at.
	read map[string]int
	out  []snapshot
	warn func(format string, args ...any)
	full bool
	// creds are the identities of the files in referenceDenied, of the
	// directories in referenceStateDirs and of the Git credential store, so
	// a link to one under another name is not copied either.
	creds credentials
}

// agentReferenceSnapshots returns snapshots of the files that the copied
// configuration of h names in its References (see agent.ReferenceKind):
// regular files in the home directory, outside referenceDenied, copied to
// the same place in the guest home and checked for secrets like the rest of
// the agent configuration. References are read only from files that the
// guest gets from the host configuration, not from those that configured,
// the guest paths of the workspace snapshots, replace. Destinations in taken,
// already copied, and those that overlap a share or a configured snapshot
// are left out. via of each snapshot is the file that names it.
func agentReferenceSnapshots(h agent.Harness, home string, shares []vm.Share, configured []string, taken map[string]bool, warn func(format string, args ...any)) []snapshot {
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		realHome = home
	}
	c := &referenceCollector{h: h, home: home, realHome: realHome, shares: shares, configured: configured, taken: taken, read: map[string]int{}, warn: warn}
	for _, name := range referenceDenied {
		c.creds.protect(home, name)
	}
	for _, name := range referenceStateDirs {
		if info, err := os.Stat(filepath.Join(home, name)); err == nil && info.IsDir() { //nolint:gosec // G703: jailoc directory in the user's home
			c.creds.dirs = append(c.creds.dirs, protected{dir: name, info: info})
		}
	}
	// Git reads its credential store from $XDG_CONFIG_HOME/git when set, and
	// --config or JAILOC_CONFIG can put the jailoc configuration anywhere.
	files := []string{config.ConfigPath()}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		files = append(files, filepath.Join(xdg, "git", "credentials"))
	}
	for _, p := range files {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() { //nolint:gosec // G703: Git credential store or jailoc configuration
			c.creds.files = append(c.creds.files, protected{dir: strings.TrimPrefix(displayHome(p, home), "~/"), info: info})
		}
	}
	for _, r := range h.References {
		src := filepath.Join(home, filepath.FromSlash(r.Path))
		info, err := os.Stat(src) //nolint:gosec // G703: agent configuration in the user's home
		if err != nil {
			continue
		}
		if !info.IsDir() {
			// Not a FIFO or a device: reading it can block.
			if info.Mode().IsRegular() && c.inGuest(r.Path) {
				c.readRefs(src, r.Kind, 0)
			}
			continue
		}
		// walkSnapshot resolves a linked directory, as the agent does.
		err = walkSnapshot(src, nil, nil, func(_, inDir string, d fs.DirEntry) error {
			if !d.Type().IsRegular() {
				return nil
			}
			if referenceFile(r.Kind, inDir) && c.inGuest(path.Join(r.Path, inDir)) {
				c.readRefs(filepath.Join(src, filepath.FromSlash(inDir)), r.Kind, 0)
			}
			return nil
		})
		if err != nil {
			warn("cannot read %s for the files it names: %v", displayHome(src, home), err)
		}
	}
	return c.out
}

// referenceFile reports whether the agent reads rel, a file in a reference
// directory of kind: Claude Code rules are Markdown files at any depth,
// GitHub Copilot CLI hook files the JSON files directly in the directory.
func referenceFile(kind agent.ReferenceKind, rel string) bool {
	switch kind {
	case agent.ClaudeImports:
		return strings.HasSuffix(rel, ".md")
	case agent.CopilotHookCommands:
		return !strings.Contains(rel, "/") && strings.HasSuffix(rel, ".json")
	default:
		return true
	}
}

// copied reports whether the guest gets rel, relative to the home
// directory, from the host configuration that import_agent_config copies:
// not when a configured snapshot replaces it, and not when a share overlaps
// the configuration entry that holds it, which keeps the whole entry out of
// the VM.
func (c *referenceCollector) copied(rel string) bool {
	if !c.h.Copies(rel) || c.configuredAt(guestHome+"/"+rel) {
		return false
	}
	return !slices.ContainsFunc(c.h.ConfigFiles, func(cf agent.ConfigFile) bool {
		return (rel == cf.Path || strings.HasPrefix(rel, cf.Path+"/")) && c.shared(guestHome+"/"+cf.Path)
	})
}

// inGuest reports whether the guest reads rel, a file the agent
// configuration copies, as the host does. The copy resolves a configuration
// entry that is a link but keeps the links inside an entry as they are, so
// a path through an absolute link, or through a relative one that leaves
// the entry or reaches a file the copy leaves out, dangles in the guest.
func (c *referenceCollector) inGuest(rel string) bool {
	if !c.copied(rel) {
		return false
	}
	i := slices.IndexFunc(c.h.ConfigFiles, func(cf agent.ConfigFile) bool {
		return rel == cf.Path || strings.HasPrefix(rel, cf.Path+"/")
	})
	if i < 0 {
		return false
	}
	entry := c.h.ConfigFiles[i].Path
	root, err := filepath.EvalSymlinks(filepath.Join(c.home, filepath.FromSlash(entry)))
	if err != nil {
		return false
	}
	var cur, rest []string
	if rel != entry {
		rest = strings.Split(strings.TrimPrefix(rel, entry+"/"), "/")
	}
	for hops := 0; len(rest) > 0; {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return false
			}
			cur = cur[:len(cur)-1]
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(path.Join(append(cur, name)...)))
		info, err := os.Lstat(p)
		if err != nil {
			return false
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			cur = append(cur, name)
			continue
		}
		if hops++; hops > maxAliasHops {
			return false
		}
		link, err := os.Readlink(p)
		if err != nil || filepath.IsAbs(link) {
			return false
		}
		rest = append(strings.Split(filepath.ToSlash(link), "/"), rest...)
	}
	return c.copied(path.Join(append([]string{entry}, cur...)...))
}

// shared reports whether dest lies in jailoc's guest directory or overlaps
// a share.
func (c *referenceCollector) shared(dest string) bool {
	return overlaps(dest, guest.Dir) || slices.ContainsFunc(c.shares, func(s vm.Share) bool {
		return s.GuestPath != "" && overlaps(dest, s.GuestPath)
	})
}

// configuredAt reports whether a configured snapshot overlaps dest.
func (c *referenceCollector) configuredAt(dest string) bool {
	return slices.ContainsFunc(c.configured, func(p string) bool { return overlaps(dest, p) })
}

// printReferences tells which files the agent configuration names that
// import_agent_config copies, grouped by the file that names them.
func printReferences(wsName, home string, refs []snapshot) {
	var order []string
	byVia := map[string][]string{}
	for _, r := range refs {
		if _, ok := byVia[r.via]; !ok {
			order = append(order, r.via)
		}
		byVia[r.via] = append(byVia[r.via], displayHome(r.Host, home))
	}
	for _, via := range order {
		fmt.Fprintf(os.Stderr, "workspace %q: import_agent_config: copying what %s names: %s\n", wsName, displayHome(via, home), strings.Join(byVia[via], ", "))
	}
}

// readRefs adds the files that p, a configuration file of kind, names.
// hops is the number of imports from a configuration file to p.
func (c *referenceCollector) readRefs(p string, kind agent.ReferenceKind, hops int) {
	if seen, ok := c.read[p]; ok && seen <= hops {
		return
	}
	c.read[p] = hops
	data, err := readLimited(p)
	if err != nil {
		c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
		return
	}
	dir := filepath.Dir(p)
	switch kind {
	case agent.OpenCode1Config, agent.OpenCode2Config:
		instructions, files, err := openCodeReferences(data)
		if err != nil {
			c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
			return
		}
		for _, e := range instructions {
			// OpenCode looks for relative entries in the project, which
			// the workspace shares.
			if target, ok := c.target(e, dir, p, false); ok {
				c.addGlob(target, p, kind == agent.OpenCode1Config)
			}
		}
		for _, f := range files {
			if target, ok := c.target(f, dir, p, true); ok {
				c.add(target, p)
			}
		}
	case agent.OmOPromptFiles:
		files, err := omoReferences(data)
		if err != nil {
			c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
			return
		}
		for _, f := range files {
			target, ok := c.target(f, dir, p, true)
			if !ok {
				continue
			}
			if !slices.ContainsFunc(omoPromptRoots, func(r string) bool { return within(target, filepath.Join(c.home, r)) }) {
				c.warn("not copying %s, which %s names: OmO reads prompt files only from ~/%s", displayHome(target, c.home), displayHome(p, c.home), strings.Join(omoPromptRoots, ", ~/"))
				continue
			}
			c.add(target, p)
		}
	case agent.ClaudeImports, agent.AntigravityIncludes:
		imports := claudeImports(data)
		if kind == agent.AntigravityIncludes {
			imports = antigravityIncludes(data)
		}
		for _, imp := range imports {
			target, ok := c.target(imp, dir, p, true)
			if !ok {
				continue
			}
			if _, err := os.Lstat(target); err != nil && kind == agent.ClaudeImports {
				// "See @notes.md." ends the sentence, not the path.
				if trimmed := strings.TrimRight(imp, ".,;:!?)]}>"); trimmed != imp && trimmed != "" {
					target, ok = c.target(trimmed, dir, p, true)
				}
			}
			if ok && c.add(target, p) && hops+1 < maxImportHops {
				c.readRefs(target, kind, hops+1)
			}
		}
	case agent.ClaudeCommands, agent.CopilotHookCommands, agent.VibeHookCommands:
		commands, err := hookCommands(data, kind)
		if err != nil {
			c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
			return
		}
		for _, cmd := range commands {
			c.addCommand(cmd, p)
		}
	}
}

// readLimited reads p, or its first maxScanSize bytes: the secret check
// rejects a larger copy. p must be a regular file; opening it does not block
// when it has been replaced with a FIFO.
func readLimited(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: agent configuration in the user's home
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	return io.ReadAll(io.LimitReader(f, maxScanSize))
}

// target returns the host path of ref, a reference in via, a file in dir:
// ~/... in the home directory, anything else relative to dir when relative
// is set. An absolute path is not copied: the guest home is /home/agent, so
// the guest has the path only when a share holds it; otherwise the user is
// told to write it ~/....
func (c *referenceCollector) target(ref, dir, via string, relative bool) (string, bool) {
	if rest, ok := strings.CutPrefix(ref, "~/"); ok {
		return filepath.Join(c.home, filepath.FromSlash(rest)), true
	}
	if filepath.IsAbs(ref) {
		if !slices.ContainsFunc(c.shares, func(s vm.Share) bool { return s.GuestPath != "" && within(ref, s.GuestPath) }) {
			c.warn("not copying %s, which %s names by absolute path: the VM has no such path, so write it ~/... to have jailoc copy it, or share its directory with paths", ref, displayHome(via, c.home))
		}
		return "", false
	}
	if !relative {
		return "", false
	}
	return filepath.Join(dir, filepath.FromSlash(ref)), true
}

// add copies target, a file that via names, and reports whether the guest
// gets it: copied by the agent configuration already or added now.
func (c *referenceCollector) add(target, via string) bool {
	if !within(target, c.home) {
		return false
	}
	rel, err := filepath.Rel(c.home, target)
	if err != nil || rel == "." {
		return false
	}
	rel = filepath.ToSlash(rel)
	if c.copied(rel) {
		// The agent configuration copies it; what it names counts only when
		// the guest reads the same file.
		return c.inGuest(rel)
	}
	dest := guestHome + "/" + rel
	// A configured snapshot or a share replaces even a default destination,
	// so the host file there is neither copied nor read.
	if c.configuredAt(dest) || c.shared(dest) {
		return false
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false
	}
	info, err := os.Stat(real) //nolint:gosec // G703: a file the agent configuration names, checked below
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	realRel, err := filepath.Rel(c.realHome, real)
	if denied(rel) || err != nil || !within(real, c.realHome) || denied(filepath.ToSlash(realRel)) || c.creds.holds([]string{target, real}, info) != "" {
		c.warn("not copying %s, which %s names: it is outside the home directory or holds credentials", displayHome(target, c.home), displayHome(via, c.home))
		return false
	}
	if c.taken[dest] {
		// Only a file named earlier is copied as it is on the host. Another
		// default snapshot there, such as the rewritten Git configuration,
		// is not the host file, so what the host file names is not followed.
		return slices.ContainsFunc(c.out, func(s snapshot) bool { return s.Container == dest })
	}
	if len(c.out) >= maxReferencedFiles {
		if !c.full {
			c.full = true
			c.warn("not copying more than %d files that the agent configuration names; copy the ones it needs with snapshots", maxReferencedFiles)
		}
		return false
	}
	c.taken[dest] = true
	// The resolved path is copied, and staging copies it only while it is
	// still a regular file, so a link swapped in later cannot redirect it.
	c.out = append(c.out, snapshot{Mount: mountOf(filepath.Join(c.home, realRel), dest), scan: agentSecretScan, via: via, regular: true, info: info})
	return true
}

// denied reports whether rel, relative to the home directory, is or lies in
// referenceDenied or referenceStateDirs.
func denied(rel string) bool {
	in := func(d string) bool { return rel == d || strings.HasPrefix(rel, d+"/") }
	return slices.ContainsFunc(referenceDenied, in) || slices.ContainsFunc(referenceStateDirs, in)
}

// addGlob copies the files that pattern, an OpenCode instructions entry
// resolved to an absolute path, matches; via names it. Elements are
// path.Match patterns, and ** matches any number of directories; OpenCode 1
// (v1) matches wildcards only in the file name. Brace and extended glob
// patterns are not expanded. The walk stays in the home directory, does not
// follow symbolic links and stops after maxGlobVisits entries.
func (c *referenceCollector) addGlob(pattern, via string, v1 bool) {
	elems := strings.Split(filepath.ToSlash(pattern), "/")
	i := slices.IndexFunc(elems, func(e string) bool { return strings.ContainsAny(e, "*?[") })
	if unsupportedGlob(pattern) {
		c.warn("not copying what %s names with %s: jailoc matches only *, ?, [...] and ** in instructions, so list the files one by one or with those wildcards", displayHome(via, c.home), displayHome(pattern, c.home))
		return
	}
	if i < 0 {
		c.add(pattern, via)
		return
	}
	if v1 && i < len(elems)-1 {
		c.warn("not copying what %s names with %s: OpenCode 1 matches wildcards only in the file name", displayHome(via, c.home), displayHome(pattern, c.home))
		return
	}
	pats := elems[i:]
	for _, p := range pats {
		if _, err := path.Match(p, ""); err != nil {
			c.warn("not copying what %s names with %s: %v", displayHome(via, c.home), displayHome(pattern, c.home), err)
			return
		}
	}
	base := filepath.FromSlash(strings.Join(elems[:i], "/"))
	if base == "" {
		base = string(filepath.Separator)
	}
	if !within(base, c.home) {
		return
	}
	visits := 0
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == base {
				return fs.SkipAll
			}
			return nil //nolint:nilerr // an unreadable directory holds no matches; OpenCode skips it too
		}
		if visits++; visits > maxGlobVisits {
			c.warn("stopped looking for the files that %s names with %s after %d entries", displayHome(via, c.home), displayHome(pattern, c.home), maxGlobVisits)
			return fs.SkipAll
		}
		rel, err := filepath.Rel(base, p)
		if err != nil || rel == "." {
			return err
		}
		names := strings.Split(filepath.ToSlash(rel), "/")
		if d.IsDir() {
			if !globPrefix(pats, names) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && globMatch(pats, names) {
			c.add(p, via)
		}
		return nil
	})
	if err != nil {
		c.warn("cannot read %s for the files that %s names: %v", displayHome(base, c.home), displayHome(via, c.home), err)
	}
}

// unsupportedGlob reports whether pattern uses brace or extended glob syntax,
// which OpenCode expands and jailoc does not.
func unsupportedGlob(pattern string) bool {
	if strings.Contains(pattern, "{") && strings.Contains(pattern, "}") {
		return true
	}
	for _, op := range []string{"!(", "@(", "+(", "*(", "?("} {
		if strings.Contains(pattern, op) {
			return true
		}
	}
	return false
}

// globMatch reports whether the path elements names match pats, where **
// matches any number of elements. It takes at most len(pats)*len(names)
// steps.
func globMatch(pats, names []string) bool {
	// match[j] reports whether pats[i:] matches names[j:], computed from the
	// last pattern back.
	match := make([]bool, len(names)+1)
	match[len(names)] = true
	for i := len(pats) - 1; i >= 0; i-- {
		next := make([]bool, len(names)+1)
		for j := len(names); j >= 0; j-- {
			switch {
			case pats[i] == "**":
				next[j] = match[j] || (j < len(names) && next[j+1])
			case j < len(names):
				ok, _ := path.Match(pats[i], names[j])
				next[j] = ok && match[j+1]
			}
		}
		match = next
	}
	return match[0]
}

// globPrefix reports whether a path below the directory with the elements
// names may match pats.
func globPrefix(pats, names []string) bool {
	for i, n := range names {
		if i >= len(pats) {
			return false
		}
		if pats[i] == "**" {
			return true
		}
		if ok, _ := path.Match(pats[i], n); !ok {
			return false
		}
	}
	return len(names) < len(pats)
}

// fileSubstitution is an OpenCode {file:path} substitution.
var fileSubstitution = regexp.MustCompile(`\{file:([^}]+)\}`)

// openCodePromptFields are where OpenCode configuration holds prompts that
// read a file with {file:...}: the agent prompt of OpenCode 1
// (agent.<id>.prompt, also for modes), the agent system prompt of OpenCode 2
// (agents.<id>.system) and command templates. Other values, such as an
// apiKey read from a file, are not followed.
var openCodePromptFields = [][]string{
	{"agent", "*", "prompt"},
	{"agents", "*", "system"},
	{"agents", "*", "prompt"},
	{"mode", "*", "prompt"},
	{"command", "*", "template"},
}

// openCodeReferences returns the instructions entries of an OpenCode
// configuration file that are not URLs, and the paths of the {file:...}
// substitutions in its openCodePromptFields.
func openCodeReferences(data []byte) (instructions, files []string, err error) {
	v, err := hujson.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range fieldStrings(v, "instructions") {
		if s != "" && !strings.Contains(s, "://") {
			instructions = append(instructions, s)
		}
	}
	for _, field := range openCodePromptFields {
		for _, s := range fieldStrings(v, field...) {
			for _, m := range fileSubstitution.FindAllStringSubmatch(s, -1) {
				files = append(files, strings.TrimSpace(m[1]))
			}
		}
	}
	return instructions, files, nil
}

// omoPromptFields are where OmO configuration takes file:// prompts.
var omoPromptFields = [][]string{
	{"agents", "*", "prompt"},
	{"agents", "*", "prompt_append"},
	{"categories", "*", "prompt_append"},
}

// omoReferences returns the paths of the file:// URIs in the omoPromptFields
// of an OmO configuration file.
func omoReferences(data []byte) ([]string, error) {
	v, err := hujson.Parse(data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, field := range omoPromptFields {
		for _, s := range fieldStrings(v, field...) {
			rest, ok := strings.CutPrefix(s, "file://")
			if !ok {
				continue
			}
			if p, err := url.PathUnescape(rest); err == nil && p != "" {
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// hookCommand is a command that agent settings run.
type hookCommand struct {
	// command is the shell command, or the program of an exec form command.
	command string
	// exec is set for an exec form command, which runs without a shell.
	exec bool
}

// hookCommands returns the commands of Claude Code settings (command hooks
// and the file suggestion command), of a GitHub Copilot CLI hook file
// (command hooks: bash, else command; exec form exec) or of a Mistral Vibe
// hooks.toml. Credential helpers such as apiKeyHelper are not followed.
func hookCommands(data []byte, kind agent.ReferenceKind) ([]hookCommand, error) {
	if kind == agent.VibeHookCommands {
		return vibeHookCommands(data)
	}
	v, err := hujson.Parse(data)
	if err != nil {
		return nil, err
	}
	var out []hookCommand
	if kind == agent.ClaudeCommands {
		for _, h := range fieldValues(v, "hooks", "*", "*", "hooks", "*") {
			if cmd, ok := claudeCommand(h); ok {
				out = append(out, cmd)
			}
		}
		for _, h := range fieldValues(v, "fileSuggestion") {
			if cmd, ok := claudeCommand(h); ok {
				out = append(out, cmd)
			}
		}
		return out, nil
	}
	for _, h := range fieldValues(v, "hooks", "*", "*") {
		if t, ok := fieldString(h, "type"); ok && t != "command" {
			continue
		}
		if exe, ok := fieldString(h, "exec"); ok {
			out = append(out, hookCommand{command: exe, exec: true})
			continue
		}
		for _, key := range []string{"bash", "command"} {
			if s, ok := fieldString(h, key); ok {
				out = append(out, hookCommand{command: s})
				break
			}
		}
	}
	return out, nil
}

// vibeHookCommands returns the commands of the [[hooks]] entries of a
// Mistral Vibe hooks.toml, which run in a shell.
func vibeHookCommands(data []byte) ([]hookCommand, error) {
	var file struct {
		Hooks []struct {
			Command string `toml:"command"`
		} `toml:"hooks"`
	}
	// The parser's error quotes the file's keys and values, which can be
	// credentials, so it is not returned.
	if _, err := toml.Decode(string(data), &file); err != nil {
		return nil, errors.New("invalid TOML")
	}
	out := make([]hookCommand, 0, len(file.Hooks))
	for _, h := range file.Hooks {
		out = append(out, hookCommand{command: h.Command})
	}
	return out, nil
}

// claudeCommand returns the command of a Claude Code command handler: the
// shell form command alone, or the exec form command with args.
func claudeCommand(h hujson.Value) (hookCommand, bool) {
	if t, _ := fieldString(h, "type"); t != "command" {
		return hookCommand{}, false
	}
	s, ok := fieldString(h, "command")
	if !ok {
		return hookCommand{}, false
	}
	return hookCommand{command: s, exec: len(fieldValues(h, "args")) > 0}, true
}

// shellSpecial are the characters that make a shell word more than a path.
const shellSpecial = " \t\n\"'\\$`;&|<>(){}*?[]#"

// addCommand copies the script that cmd, a command in via, runs when the
// command is the script alone: a shell command written ~/..., $HOME/... or
// ${HOME}/... without arguments or shell syntax. Commands that also pass
// arguments or run an interpreter are not guessed at; the user is told to
// copy their scripts with snapshots.
func (c *referenceCollector) addCommand(cmd hookCommand, via string) {
	s := strings.TrimSpace(cmd.command)
	if cmd.exec {
		// An exec form command runs without a shell, so only an absolute
		// path names a file, which the VM does not have.
		if filepath.IsAbs(s) {
			c.target(s, "", via, false)
		}
		return
	}
	for _, prefix := range []string{"~/", "$HOME/", "${HOME}/"} {
		rest, ok := strings.CutPrefix(s, prefix)
		if !ok {
			continue
		}
		if rest != "" && !strings.ContainsAny(rest, shellSpecial) {
			c.add(filepath.Join(c.home, filepath.FromSlash(rest)), via)
			return
		}
		break
	}
	if filepath.IsAbs(s) && !strings.ContainsAny(s, shellSpecial) {
		c.target(s, "", via, false)
		return
	}
	for w := range strings.FieldsSeq(s) {
		w = strings.Trim(w, `"'`)
		if strings.HasPrefix(w, "~/") || strings.HasPrefix(w, "$HOME/") || strings.HasPrefix(w, "${HOME}/") {
			c.warn("not copying the files that a hook command in %s runs: jailoc copies a script only when the command is its path alone, so copy them with snapshots", displayHome(via, c.home))
			return
		}
	}
}

// fieldValues returns the values under v at keys, where "*" stands for every
// member of an object or element of an array.
func fieldValues(v hujson.Value, keys ...string) []hujson.Value {
	vals := []hujson.Value{v}
	for _, key := range keys {
		var next []hujson.Value
		for _, v := range vals {
			switch t := v.Value.(type) {
			case *hujson.Object:
				for _, m := range t.Members {
					if key == "*" || memberName(m) == key {
						next = append(next, m.Value)
					}
				}
			case *hujson.Array:
				if key == "*" {
					next = append(next, t.Elements...)
				}
			}
		}
		vals = next
	}
	return vals
}

// fieldStrings returns the strings under v at keys (see fieldValues),
// including the elements of a string array there.
func fieldStrings(v hujson.Value, keys ...string) []string {
	var out []string
	for _, f := range fieldValues(v, keys...) {
		if s, ok := stringValue(f); ok {
			out = append(out, s)
			continue
		}
		if arr, ok := f.Value.(*hujson.Array); ok {
			for _, e := range arr.Elements {
				if s, ok := stringValue(e); ok {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// fieldString returns the string member key of the object v.
func fieldString(v hujson.Value, key string) (string, bool) {
	for _, f := range fieldValues(v, key) {
		if s, ok := stringValue(f); ok {
			return s, true
		}
	}
	return "", false
}

// memberName returns the decoded name of an object member.
func memberName(m hujson.ObjectMember) string {
	s, _ := stringValue(m.Name)
	return s
}

// stringValue returns the decoded string of a JSON string value.
func stringValue(v hujson.Value) (string, bool) {
	lit, ok := v.Value.(hujson.Literal)
	if !ok || lit.Kind() != '"' {
		return "", false
	}
	return lit.String(), true
}

var (
	// htmlComment is an HTML comment, which Claude Code drops before it
	// reads imports.
	htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	// antigravityInclude is an Antigravity rule include, @[label](path).
	antigravityInclude = regexp.MustCompile(`@\[[^\]\n]*\]\(([^)\s]+)\)`)
)

// claudeImports returns the @path imports of a Claude Code memory file
// outside HTML comments, code blocks and code spans: an @ at the start of a
// line or after white space, up to the next white space that no backslash
// escapes. Quoted paths are not imports.
func claudeImports(data []byte) []string {
	var out []string
	for _, line := range markdownLines(htmlComment.ReplaceAllString(string(data), "")) {
		for i := 0; i < len(line); i++ {
			if line[i] != '@' || (i > 0 && !isSpace(line[i-1])) {
				continue
			}
			var b strings.Builder
			j := i + 1
			for ; j < len(line) && !isSpace(line[j]); j++ {
				if line[j] == '\\' && j+1 < len(line) {
					j++
				}
				b.WriteByte(line[j])
			}
			i = j
			p := b.String()
			if p == "" || strings.ContainsAny(p[:1], `"'@`) || strings.Contains(p, "://") {
				continue
			}
			out = append(out, p)
		}
	}
	return out
}

// antigravityIncludes returns the paths of the @[label](path) includes of an
// Antigravity rule file outside code blocks and code spans.
func antigravityIncludes(data []byte) []string {
	var out []string
	for _, line := range markdownLines(string(data)) {
		for _, m := range antigravityInclude.FindAllStringSubmatch(line, -1) {
			if !strings.Contains(m[1], "://") {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// markdownLines returns the lines of text outside fenced code blocks, with
// code spans blanked. A code span can continue on the next lines of its
// paragraph, up to a blank line or a fence.
func markdownLines(text string) []string {
	var out, para []string
	flush := func() {
		if len(para) > 0 {
			out = append(out, strings.Split(blankCodeSpans(strings.Join(para, "\n")), "\n")...)
			para = para[:0]
		}
	}
	fence := ""
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if marker := fenceMarker(trimmed); marker != "" {
			flush()
			switch {
			case fence == "":
				fence = marker
			case marker[0] == fence[0] && len(marker) >= len(fence) && strings.TrimSpace(trimmed[len(marker):]) == "":
				// Only a run as long as the opening one, with nothing after
				// it, closes the block; other lines in it are its content.
				fence = ""
			}
			continue
		}
		switch {
		case fence != "":
		case strings.TrimSpace(line) == "":
			flush()
		default:
			para = append(para, line)
		}
	}
	flush()
	return out
}

// blankCodeSpans replaces the code spans of text with a space each. A span
// opens with a run of backticks and closes with the next run of the same
// length; a run without one is literal text.
func blankCodeSpans(text string) string {
	var b strings.Builder
	// unclosed holds the run lengths that no later run closes, so each
	// length is searched to the end of text once.
	unclosed := map[int]bool{}
	for i := 0; i < len(text); {
		if text[i] != '`' {
			b.WriteByte(text[i])
			i++
			continue
		}
		n := backtickRun(text, i)
		end := -1
		for j := i + n; j < len(text) && !unclosed[n]; {
			if text[j] != '`' {
				j++
				continue
			}
			m := backtickRun(text, j)
			if m == n {
				end = j + m
				break
			}
			j += m
		}
		if end < 0 {
			unclosed[n] = true
			b.WriteString(text[i : i+n])
			i += n
			continue
		}
		b.WriteByte(' ')
		i = end
	}
	return b.String()
}

// backtickRun returns the length of the run of backticks at line[i:].
func backtickRun(line string, i int) int {
	n := 0
	for i+n < len(line) && line[i+n] == '`' {
		n++
	}
	return n
}

// fenceMarker returns the run of backticks or tildes that opens or closes a
// fenced code block at the start of line, or "".
func fenceMarker(line string) string {
	for _, ch := range []string{"`", "~"} {
		n := len(line) - len(strings.TrimLeft(line, ch))
		if n >= 3 {
			return strings.Repeat(ch, n)
		}
	}
	return ""
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r'
}
