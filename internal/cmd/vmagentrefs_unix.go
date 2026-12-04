//go:build darwin || linux

package cmd

import (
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

	"github.com/tailscale/hujson"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
)

// maxReferencedFiles caps the files that the references of the agent
// configuration add to import_agent_config.
const maxReferencedFiles = 256

// maxGlobVisits caps the directory entries that one instructions glob visits.
const maxGlobVisits = 10000

// referenceDenied are paths under the home directory, and the directories
// whose files, that a reference never copies: credentials of SSH, GnuPG,
// cloud and container tools, Git and the agents.
var referenceDenied = []string{
	".ssh", ".gnupg", ".aws", ".docker", ".kube", ".config/gh",
	".git-credentials", ".config/git/credentials", ".netrc",
	".claude.json", ".claude/.credentials.json",
	".local/share/opencode/auth.json", ".pi/agent/auth.json",
}

// referenceCollector gathers the files that the agent configuration names.
type referenceCollector struct {
	h        agent.Harness
	home     string
	realHome string
	shares   []vm.Share
	// taken are the guest destinations already copied.
	taken map[string]bool
	// read are the files whose references were read.
	read map[string]bool
	out  []snapshot
	warn func(format string, args ...any)
	full bool
}

// agentReferenceSnapshots returns snapshots of the files that the copied
// configuration of h names in its References (see agent.ReferenceKind):
// regular files in the home directory, outside referenceDenied, copied to
// the same place in the guest home and checked for secrets like the rest of
// the agent configuration. Destinations in taken, already copied, and those
// that overlap a share are left out. via of each snapshot is the file that
// names it.
func agentReferenceSnapshots(h agent.Harness, home string, shares []vm.Share, taken map[string]bool, warn func(format string, args ...any)) []snapshot {
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		realHome = home
	}
	c := &referenceCollector{h: h, home: home, realHome: realHome, shares: shares, taken: taken, read: map[string]bool{}, warn: warn}
	for _, r := range h.References {
		src := filepath.Join(home, filepath.FromSlash(r.Path))
		info, err := os.Stat(src) //nolint:gosec // G703: agent configuration in the user's home
		if err != nil {
			continue
		}
		if !info.IsDir() {
			if h.Copies(r.Path) {
				c.readRefs(src, r.Kind, src, 0)
			}
			continue
		}
		err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(home, p)
			if err == nil && d.Type().IsRegular() && h.Copies(filepath.ToSlash(rel)) {
				c.readRefs(p, r.Kind, p, 0)
			}
			return nil
		})
		if err != nil {
			warn("cannot read %s for the files it names: %v", displayHome(src, home), err)
		}
	}
	return c.out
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
// root is the file the imports of p started from and depth the number of
// imports from it to p.
func (c *referenceCollector) readRefs(p string, kind agent.ReferenceKind, root string, depth int) {
	if c.read[p] {
		return
	}
	c.read[p] = true
	data, err := readLimited(p)
	if err != nil {
		c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
		return
	}
	dir := filepath.Dir(p)
	switch kind {
	case agent.OpenCodeInstructions:
		instructions, files, err := openCodeReferences(data)
		if err != nil {
			c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
			return
		}
		for _, e := range instructions {
			c.addGlob(c.resolve(e, dir, true), p)
		}
		for _, f := range files {
			c.add(c.resolve(f, dir, true), p)
		}
	case agent.OmOPromptFiles:
		files, err := omoReferences(data)
		if err != nil {
			c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
			return
		}
		for _, f := range files {
			c.add(c.resolve(f, dir, true), p)
		}
	case agent.ClaudeImports, agent.GeminiImports:
		gemini := kind == agent.GeminiImports
		maxDepth := 4
		if gemini {
			maxDepth = 5
		}
		for _, imp := range markdownImports(data, gemini) {
			target := c.resolve(imp, dir, !gemini)
			if gemini && !within(target, filepath.Dir(root)) {
				continue
			}
			if c.add(target, p) && depth+1 < maxDepth {
				c.readRefs(target, kind, root, depth+1)
			}
		}
	case agent.ClaudeCommands, agent.CopilotHookCommands:
		files, err := commandReferences(data, kind)
		if err != nil {
			c.warn("cannot read %s for the files it names: %v", displayHome(p, c.home), err)
			return
		}
		for _, f := range files {
			c.add(c.resolve(f, dir, true), p)
		}
	}
}

// readLimited reads p, or its first maxScanSize bytes: the secret check
// rejects a larger copy.
func readLimited(p string) ([]byte, error) {
	f, err := os.Open(p) //nolint:gosec // G304: agent configuration in the user's home
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxScanSize))
}

// resolve returns the host path of the reference ref in a file in dir:
// ~/... in the home directory when tilde is set, $HOME/... and ${HOME}/...
// likewise, an absolute path as is, anything else relative to dir.
func (c *referenceCollector) resolve(ref, dir string, tilde bool) string {
	for _, prefix := range []string{"~/", "$HOME/", "${HOME}/"} {
		if rest, ok := strings.CutPrefix(ref, prefix); ok && (tilde || prefix != "~/") {
			return filepath.Join(c.home, filepath.FromSlash(rest))
		}
	}
	if filepath.IsAbs(ref) {
		return filepath.Clean(ref)
	}
	return filepath.Join(dir, filepath.FromSlash(ref))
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
	if c.h.Copies(rel) {
		return true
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
	if denied(rel) || err != nil || !within(real, c.realHome) || denied(filepath.ToSlash(realRel)) {
		c.warn("not copying %s, which %s names: it is outside the home directory or holds credentials", displayHome(target, c.home), displayHome(via, c.home))
		return false
	}
	dest := guestHome + "/" + rel
	if c.taken[dest] {
		return true
	}
	if overlaps(dest, guest.Dir) || slices.ContainsFunc(c.shares, func(s vm.Share) bool {
		return s.GuestPath != "" && overlaps(dest, s.GuestPath)
	}) {
		return false
	}
	if len(c.out) >= maxReferencedFiles {
		if !c.full {
			c.full = true
			c.warn("not copying more than %d files that the agent configuration names; list the ones it needs with import_config_extra or snapshots", maxReferencedFiles)
		}
		return false
	}
	c.taken[dest] = true
	s := snapshot{Mount: mountOf(target, dest), scan: agentSecretScan, via: via}
	c.out = append(c.out, s)
	return true
}

// denied reports whether rel, relative to the home directory, is or lies in
// referenceDenied.
func denied(rel string) bool {
	return slices.ContainsFunc(referenceDenied, func(d string) bool {
		return rel == d || strings.HasPrefix(rel, d+"/")
	})
}

// addGlob copies the files that pattern, an OpenCode instructions entry
// resolved to an absolute path, matches; via names it. Elements are
// path.Match patterns, and ** matches any number of directories. The walk
// stays in the home directory, does not follow symbolic links and stops
// after maxGlobVisits entries.
func (c *referenceCollector) addGlob(pattern, via string) {
	elems := strings.Split(filepath.ToSlash(pattern), "/")
	i := slices.IndexFunc(elems, func(e string) bool { return strings.ContainsAny(e, "*?[") })
	if i < 0 {
		c.add(pattern, via)
		return
	}
	base := filepath.FromSlash(strings.Join(elems[:i], "/"))
	if base == "" {
		base = string(filepath.Separator)
	}
	if !within(base, c.home) {
		return
	}
	pats := elems[i:]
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

// globMatch reports whether the path elements names match pats, where **
// matches any number of elements.
func globMatch(pats, names []string) bool {
	if len(pats) == 0 {
		return len(names) == 0
	}
	if pats[0] == "**" {
		return globMatch(pats[1:], names) || (len(names) > 0 && globMatch(pats, names[1:]))
	}
	if len(names) == 0 {
		return false
	}
	ok, _ := path.Match(pats[0], names[0])
	return ok && globMatch(pats[1:], names[1:])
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

// openCodeReferences returns the instructions entries of an OpenCode
// configuration file that are not URLs, and the paths of the {file:...}
// substitutions in its prompt and template values. Other values, such as
// an apiKey read from a file, are not followed.
func openCodeReferences(data []byte) (instructions, files []string, err error) {
	v, err := hujson.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	obj, ok := v.Value.(*hujson.Object)
	if !ok {
		return nil, nil, nil
	}
	for _, m := range obj.Members {
		if memberName(m) != "instructions" {
			continue
		}
		arr, ok := m.Value.Value.(*hujson.Array)
		if !ok {
			continue
		}
		for _, e := range arr.Elements {
			if s, ok := stringValue(e); ok && s != "" && !strings.Contains(s, "://") {
				instructions = append(instructions, s)
			}
		}
	}
	walkJSONStrings(v, func(name, s string) {
		if name == "prompt" || name == "template" {
			for _, m := range fileSubstitution.FindAllStringSubmatch(s, -1) {
				files = append(files, strings.TrimSpace(m[1]))
			}
		}
	})
	return instructions, files, nil
}

// omoReferences returns the paths of the file:// URIs in the prompt and
// prompt_append values of an OmO configuration file.
func omoReferences(data []byte) ([]string, error) {
	v, err := hujson.Parse(data)
	if err != nil {
		return nil, err
	}
	var out []string
	walkJSONStrings(v, func(name, s string) {
		rest, ok := strings.CutPrefix(s, "file://")
		if (name != "prompt" && name != "prompt_append") || !ok {
			return
		}
		if p, err := url.PathUnescape(rest); err == nil && p != "" {
			out = append(out, p)
		}
	})
	return out, nil
}

// commandReferences returns the paths in the commands of Claude Code
// settings (the command values under hooks and of fileSuggestion) or of a
// GitHub Copilot CLI hook file (the bash, powershell and command values
// under hooks): every word of a command written ~/..., $HOME/..., ${HOME}/...
// or as an absolute path. Credential helpers such as apiKeyHelper are not
// followed.
func commandReferences(data []byte, kind agent.ReferenceKind) ([]string, error) {
	v, err := hujson.Parse(data)
	if err != nil {
		return nil, err
	}
	obj, ok := v.Value.(*hujson.Object)
	if !ok {
		return nil, nil
	}
	keys := []string{"command"}
	if kind == agent.CopilotHookCommands {
		keys = []string{"bash", "powershell", "command"}
	}
	var out []string
	for _, m := range obj.Members {
		top := memberName(m)
		if top != "hooks" && (kind != agent.ClaudeCommands || top != "fileSuggestion") {
			continue
		}
		walkJSONStrings(m.Value, func(name, s string) {
			if slices.Contains(keys, name) {
				out = append(out, commandPaths(s)...)
			}
		})
	}
	return out, nil
}

// commandPaths returns the words of the shell command s that name a file
// in the home directory or by absolute path.
func commandPaths(s string) []string {
	var out []string
	for _, w := range strings.Fields(s) {
		w = strings.Trim(w, `"';&|()`)
		if strings.HasPrefix(w, "~/") || strings.HasPrefix(w, "$HOME/") || strings.HasPrefix(w, "${HOME}/") || strings.HasPrefix(w, "/") {
			out = append(out, w)
		}
	}
	return out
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

// walkJSONStrings calls fn with every string value under v and the name of
// the object member that holds it, or of the member that holds its array.
func walkJSONStrings(v hujson.Value, fn func(name, s string)) {
	var walk func(v hujson.Value, name string)
	walk = func(v hujson.Value, name string) {
		switch t := v.Value.(type) {
		case *hujson.Object:
			for _, m := range t.Members {
				walk(m.Value, memberName(m))
			}
		case *hujson.Array:
			for _, e := range t.Elements {
				walk(e, name)
			}
		default:
			if s, ok := stringValue(v); ok {
				fn(name, s)
			}
		}
	}
	walk(v, "")
}

var (
	// htmlComment is an HTML comment, which Claude Code drops before it
	// reads imports.
	htmlComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	// codeSpan is an inline code span.
	codeSpan = regexp.MustCompile("`[^`\n]*`")
	// markdownImport is an @path import at the start of a line or after
	// white space.
	markdownImport = regexp.MustCompile(`(?:^|\s)@(\S+)`)
)

// markdownImports returns the @path imports of a Claude Code memory file,
// or of a GEMINI.md file when gemini is set, outside code blocks and code
// spans. Gemini CLI takes only paths that start with ., / or a letter.
func markdownImports(data []byte, gemini bool) []string {
	text := string(data)
	if !gemini {
		text = htmlComment.ReplaceAllString(text, "")
	}
	var out []string
	fence := ""
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if marker := fenceMarker(trimmed); marker != "" {
			switch {
			case fence == "":
				fence = marker
			case strings.HasPrefix(trimmed, fence):
				fence = ""
			}
			continue
		}
		if fence != "" {
			continue
		}
		line = codeSpan.ReplaceAllString(line, " ")
		for _, m := range markdownImport.FindAllStringSubmatch(line, -1) {
			p := strings.TrimRight(m[1], ".,;:!?)]}>")
			if p == "" || strings.ContainsAny(p[:1], `"'@`) || strings.Contains(p, "://") {
				continue
			}
			if gemini && p[0] != '.' && p[0] != '/' && !isASCIILetter(p[0]) {
				continue
			}
			out = append(out, p)
		}
	}
	return out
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

func isASCIILetter(b byte) bool {
	return ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z')
}
