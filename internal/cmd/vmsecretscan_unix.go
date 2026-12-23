//go:build darwin || linux

package cmd

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
	"github.com/tailscale/hujson"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/workspace"
)

// scanKind is how a default snapshot is checked for secrets before the VM
// gets it.
type scanKind int

const (
	// noSecretScan leaves the snapshot unchecked: configured snapshots and
	// known_hosts.
	noSecretScan scanKind = iota
	// agentSecretScan looks for token formats in every file and for
	// secret-named keys with literal values in JSON, JSONC and TOML files of
	// the agent configuration.
	agentSecretScan
	// gitSecretScan looks for token formats and Git credential variables in a
	// Git configuration file.
	gitSecretScan
	// gitFileSecretScan looks for token formats in a file that a Git variable
	// references, such as core.excludesFile.
	gitFileSecretScan
)

// maxScanSize bounds the files checked for secrets. A larger file in the
// agent configuration cannot be checked, so it blocks the start.
const maxScanSize = 8 << 20

// secretFinding is a secret found in a host file that a default snapshot
// copies, at line (counted from 1, 0 when the whole file is concerned).
type secretFinding struct {
	file string
	line int
	what string
	git  bool
	// section and key name the Git variable on the line of a Git
	// configuration finding.
	section, key string
	// via is the agent configuration file that names the file, when the
	// agent configuration does not copy it itself.
	via string
	// dest is the guest path of the file, which differs from file when the
	// host path is the target of a symbolic link.
	dest string
}

// scanStaged checks the staged copies of the Git and agent configuration
// snapshots for secrets, so the check sees exactly what the guest gets:
// snapshots[i] is staged at dsts[i] in fsys. It returns an error listing
// every finding with the ways to fix it. A file that another snapshot
// replaces in the guest is not checked. The secrets themselves are never
// printed.
func scanStaged(ws *workspace.Resolved, fsys fs.FS, snapshots []snapshot, dsts []string) error {
	var findings []secretFinding
	// replaced[i] are the paths, relative to snapshots[i], that other
	// snapshots replace.
	replaced := make([][]string, len(snapshots))
	// aliased are the files that links with a JSON or TOML name lead to in
	// any checked copy, followed through every snapshot as the guest sees
	// them: a link in one snapshot can lead into another.
	aliased := map[string]docFormat{}
	g := guestFS{fsys: fsys, dsts: dsts}
	for _, s := range snapshots {
		g.containers = append(g.containers, s.Container)
	}
	for i, s := range snapshots {
		if s.scan == noSecretScan {
			continue
		}
		for _, o := range snapshots {
			if rel, ok := strings.CutPrefix(o.Container, s.Container+"/"); ok {
				replaced[i] = append(replaced[i], rel)
			}
		}
		if s.scan != agentSecretScan {
			continue
		}
		a, chains, err := formatAliases(g, dsts[i], s.Container, skipReplaced(replaced[i]))
		if err != nil {
			return fmt.Errorf("workspace %q: check %s for secrets: %w", ws.Name, s.Host, err)
		}
		for p, f := range a {
			aliased[p] |= f
		}
		for _, rel := range chains {
			findings = append(findings, secretFinding{
				file: filepath.Join(s.Host, filepath.FromSlash(rel)),
				what: fmt.Sprintf("is a chain of more than %d symbolic links, so jailoc cannot check the file it leads to as %s", maxAliasHops, formatOf(rel)),
				via:  s.via,
				dest: path.Join(s.Container, rel),
			})
		}
	}
	for i, s := range snapshots {
		if s.scan == noSecretScan {
			continue
		}
		// A file that a Git variable names inside the agent configuration, or
		// that a link with a JSON or TOML name in it leads to, takes the place of a
		// file the agent reads, so it gets the agent checks too.
		if s.scan == gitFileSecretScan && (aliased[dsts[i]] != plainDoc || slices.ContainsFunc(snapshots, func(o snapshot) bool {
			return o.scan == agentSecretScan && strings.HasPrefix(s.Container, o.Container+"/")
		})) {
			s.scan = agentSecretScan
		}
		f, err := scanTree(fsys, dsts[i], s, replaced[i], aliased)
		if err != nil {
			return fmt.Errorf("workspace %q: check %s for secrets: %w", ws.Name, s.Host, err)
		}
		for j := range f {
			f[j].via = s.via
		}
		findings = append(findings, f...)
	}
	if len(findings) == 0 {
		return nil
	}
	home, _ := os.UserHomeDir() // only shortens the paths in the message
	return secretsFoundError(ws, home, findings)
}

// skipReplaced reports whether rel, a path relative to a snapshot, is or
// lies in one of the replaced paths.
func skipReplaced(replaced []string) func(rel string) bool {
	return func(rel string) bool {
		return rel != "" && slices.ContainsFunc(replaced, func(r string) bool { return rel == r || strings.HasPrefix(rel, r+"/") })
	}
}

// scanTree checks the regular files of the staged copy dst of the snapshot
// s, reported by their host path, except those at or below the relative
// paths in replaced. A file is JSON or TOML when its host or guest name says
// so, or when aliased, the files that symbolic links with a JSON or TOML
// name lead to, holds its path in fsys: a named file can be a link whose
// target has another name, and a directory snapshot keeps its links.
func scanTree(fsys fs.FS, dst string, s snapshot, replaced []string, aliased map[string]docFormat) ([]secretFinding, error) {
	skip := skipReplaced(replaced)
	var out []secretFinding
	err := fs.WalkDir(fsys, dst, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, dst), "/")
		if skip(rel) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := filepath.Join(s.Host, filepath.FromSlash(rel))
		format := aliased[p] | formatOf(name) | formatOf(path.Join(s.Container, rel))
		f, err := scanFile(fsys, p, name, format, s.scan)
		for j := range f {
			f[j].dest = path.Join(s.Container, rel)
		}
		out = append(out, f...)
		return err
	})
	return out, err
}

// maxAliasHops bounds the symbolic links followed to resolve a guest path.
const maxAliasHops = 8

// guestFS is the guest's view of the staged snapshots: the snapshot with
// guest path containers[i] is staged at dsts[i] in fsys.
type guestFS struct {
	fsys       fs.FS
	containers []string
	dsts       []string
}

// staged returns the path in fsys of the guest path p, taken from the
// snapshot with the longest guest path that holds it, and whether one
// does. ancestor reports that p is a guest directory above a snapshot.
func (g guestFS) staged(p string) (sp string, ancestor, ok bool) {
	best := -1
	for i, c := range g.containers {
		switch {
		case p == c || strings.HasPrefix(p, c+"/"):
			if best < 0 || len(c) > len(g.containers[best]) {
				best = i
			}
		case p == "/" || strings.HasPrefix(c, p+"/"):
			ancestor = true
		}
	}
	if best < 0 {
		return "", ancestor, false
	}
	return path.Join(g.dsts[best], strings.TrimPrefix(p, g.containers[best])), false, true
}

// resolve follows the symbolic links in every element of the guest path p
// through the staged snapshots, as the guest does, and returns the path in
// fsys where p ends. chain reports that this takes more than maxAliasHops
// links. ok is false when p leads out of the snapshots or does not exist.
func (g guestFS) resolve(p string) (sp string, chain, ok bool) {
	rest := strings.Split(strings.TrimPrefix(path.Clean(p), "/"), "/")
	cur, hops := "/", 0
	for len(rest) > 0 {
		next := path.Join(cur, rest[0])
		rest = rest[1:]
		at, above, in := g.staged(next)
		if !in {
			if !above {
				return "", false, false
			}
			cur = next
			continue
		}
		info, err := fs.Lstat(g.fsys, at)
		if err != nil {
			return "", false, false
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if hops++; hops > maxAliasHops {
			return "", true, true
		}
		link, err := fs.ReadLink(g.fsys, at)
		if err != nil {
			return "", false, false
		}
		if path.IsAbs(link) {
			cur = "/"
		}
		rest = append(strings.Split(link, "/"), rest...)
	}
	sp, _, ok = g.staged(cur)
	return sp, false, ok
}

// formatAliases returns the paths in fsys of the files that symbolic links
// with a JSON or TOML name lead to in the staged copy dst of a snapshot whose
// guest path is container, with the format that name gives, leaving out the
// relative paths skip reports, and the relative paths of the links whose
// chain is longer than maxAliasHops, so what they lead to cannot be checked.
// Links resolve through g, so a link can lead into another snapshot, but
// never out of the snapshots.
func formatAliases(g guestFS, dst, container string, skip func(rel string) bool) (map[string]docFormat, []string, error) {
	aliased := map[string]docFormat{}
	var chains []string
	err := fs.WalkDir(g.fsys, dst, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, dst), "/")
		if skip(rel) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		format := formatOf(rel)
		if d.Type()&fs.ModeSymlink == 0 || format == plainDoc {
			return nil
		}
		sp, chain, ok := g.resolve(path.Join(container, rel))
		if chain {
			chains = append(chains, rel)
			return nil
		}
		if !ok {
			return nil
		}
		if info, err := fs.Lstat(g.fsys, sp); err == nil && info.Mode().IsRegular() {
			aliased[sp] |= format
		}
		return nil
	})
	return aliased, chains, err
}

// scanFile checks the regular file p in fsys, reported as name, as a
// document of the given format.
func scanFile(fsys fs.FS, p, name string, format docFormat, kind scanKind) ([]secretFinding, error) {
	f, err := fsys.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // read-only
	data, err := io.ReadAll(io.LimitReader(f, maxScanSize+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if len(data) > maxScanSize {
		return []secretFinding{{file: name, what: fmt.Sprintf("is larger than %d MiB, so jailoc cannot check it for secrets", maxScanSize>>20)}}, nil
	}
	return scanDoc(name, data, kind, format), nil
}

// scanData checks the content of the file name as scanDoc does, for a
// document that is JSON when json is set, and TOML when its name says so.
func scanData(name string, data []byte, kind scanKind, json bool) []secretFinding {
	format := formatOf(name) &^ jsonDoc
	if json {
		format |= jsonDoc
	}
	return scanDoc(name, data, kind, format)
}

// scanDoc checks the content of the file name, at most one finding per
// line: Git credential variables or secret-named JSON or TOML keys first,
// then token formats, in a Git configuration also in the decoded values,
// which join continued lines, and in JSON and TOML content, which format
// marks, in the decoded strings. The lines of a Git configuration copy are
// those of the host file; see rewriteGitConfig.
func scanDoc(name string, data []byte, kind scanKind, format docFormat) []secretFinding {
	var out []secretFinding
	git := kind == gitSecretScan || kind == gitFileSecretScan
	seen := map[int]bool{}
	add := func(line int, what string) {
		if !seen[line] {
			seen[line] = true
			out = append(out, secretFinding{file: name, line: line, what: what, git: git})
		}
	}
	lineAt := lineIndex(data)
	var entries []gitConfigEntry
	var strs []jsonString
	var tomlKeys []string
	var tomlStrs []tomlString
	switch kind {
	case gitSecretScan:
		entries = parseGitConfig(data)
		for _, e := range entries {
			if gitCredentialVariable(e) {
				add(e.first+1, "holds a credential")
			}
		}
	case agentSecretScan:
		// A file that links with different names lead to is checked as every
		// format they give.
		if format&jsonDoc != 0 {
			var keys []jsonSecret
			keys, strs = jsonSecrets(data, lineAt)
			for _, f := range keys {
				add(f.line, fmt.Sprintf("the key %s has a literal secret value", f.key))
			}
		}
		if format&tomlDoc != 0 {
			// The decode error is dropped: it can quote the text of the file.
			var err error
			if tomlKeys, tomlStrs, err = tomlSecrets(data); err != nil {
				out = append(out, secretFinding{file: name, what: "is not valid TOML, so jailoc cannot check it for secrets"})
			}
			for _, k := range tomlKeys {
				out = append(out, secretFinding{file: name, what: fmt.Sprintf("the key %s has a literal secret value", k)})
			}
		}
	}
	matchTokens(data, func(at int, rule string) {
		add(lineAt(at), "holds a "+rule)
	})
	for _, e := range entries {
		matchTokens([]byte(e.value), func(_ int, rule string) {
			add(e.first+1, "holds a "+rule)
		})
	}
	for _, s := range strs {
		matchTokens([]byte(s.value), func(_ int, rule string) {
			add(s.line, "holds a "+rule)
		})
	}
	// TOML values have no line, so a token that an escape hides is reported
	// by its key, unless the raw text already showed the token format.
	for _, s := range tomlStrs {
		matchTokens([]byte(s.value), func(_ int, rule string) {
			what := "holds a " + rule
			if !slices.ContainsFunc(out, func(f secretFinding) bool { return f.what == what || strings.HasPrefix(f.what, "the key "+s.key+" ") }) {
				out = append(out, secretFinding{file: name, what: fmt.Sprintf("the key %s %s", s.key, what)})
			}
		})
	}
	for i := range out {
		for _, e := range entries {
			if e.first < out[i].line && out[i].line <= e.last+1 {
				out[i].section, out[i].key = e.section, e.key
				out[i].what = fmt.Sprintf("the Git variable %s.%s %s", e.section, e.key, out[i].what)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b secretFinding) int { return a.line - b.line })
	return out
}

// gitCredentialVariable reports whether the Git variable e holds a
// credential: an HTTP header, an SMTP password or a credential password.
func gitCredentialVariable(e gitConfigEntry) bool {
	switch e.section + "." + e.key {
	case "http.extraheader", "sendemail.smtppass", "credential.password", "credential.oauthrefreshtoken":
		return e.value != ""
	case "credential.helper":
		return strings.Contains(e.value, "password=")
	}
	return false
}

// docFormat is the set of structured formats a file is checked as: the
// names that lead to it, such as links with a JSON and a TOML name, can each
// add one.
type docFormat uint8

const (
	plainDoc docFormat = 0
	jsonDoc  docFormat = 1 << (iota - 1)
	tomlDoc
)

// String names the format of a name that gives exactly one.
func (f docFormat) String() string {
	if f == tomlDoc {
		return "TOML"
	}
	return "JSON"
}

// formatOf is the format that the file name gives.
func formatOf(name string) docFormat {
	switch {
	case isJSONFile(name):
		return jsonDoc
	case isTOMLFile(name):
		return tomlDoc
	}
	return plainDoc
}

// isJSONFile reports whether the file name holds JSON or JSONC.
func isJSONFile(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".json", ".jsonc", ".json5":
		return true
	}
	return false
}

// isTOMLFile reports whether the file name holds TOML.
func isTOMLFile(name string) bool {
	return strings.ToLower(path.Ext(name)) == ".toml"
}

// lineIndex returns the function that gives the line, counted from 1, of an
// offset in data, by binary search over the newline offsets.
func lineIndex(data []byte) func(offset int) int {
	var newlines []int
	for i, c := range data {
		if c == '\n' {
			newlines = append(newlines, i)
		}
	}
	return func(offset int) int {
		n, _ := slices.BinarySearch(newlines, offset)
		return 1 + n
	}
}

// jsonSecret is a secret-named key with a literal value in a JSON file.
type jsonSecret struct {
	key  string
	line int
}

// jsonString is a decoded string value of a JSON file, at the line where
// it starts.
type jsonString struct {
	value string
	line  int
}

// jsonSecrets returns the keys of a JSON or JSONC document whose string
// values look like credentials rather than references such as {env:NAME}:
// keys whose names mark secrets, and every key of a headers, env or
// environment object, where agents keep HTTP headers and the environment of
// MCP servers. It also returns every decoded string value, including array
// elements, for the token formats, which escapes such as \/ or \u005f would
// hide in the raw text. A document that does not parse has none; its lines
// are still checked for token formats.
func jsonSecrets(data []byte, lineAt func(offset int) int) ([]jsonSecret, []jsonString) {
	v, err := hujson.Parse(data)
	if err != nil {
		return nil, nil
	}
	var keys []jsonSecret
	var strs []jsonString
	line := func(v *hujson.Value) int { return lineAt(v.StartOffset) }
	var walk func(v *hujson.Value, at string, values bool)
	walk = func(v *hujson.Value, at string, values bool) {
		switch t := v.Value.(type) {
		case hujson.Literal:
			if t.Kind() == '"' {
				strs = append(strs, jsonString{value: t.String(), line: line(v)})
			}
		case *hujson.Object:
			for i := range t.Members {
				m := &t.Members[i]
				name := m.Name.Value.(hujson.Literal).String()
				key := strings.TrimPrefix(at+"."+name, ".")
				if lit, ok := m.Value.Value.(hujson.Literal); ok && lit.Kind() == '"' && literalSecret(name, lit.String(), values) {
					keys = append(keys, jsonSecret{key: key, line: line(&m.Value)})
				}
				walk(&m.Value, key, slices.Contains(secretValueObjects, strings.ToLower(name)))
			}
		case *hujson.Array:
			for i := range t.Elements {
				walk(&t.Elements[i], at+"["+strconv.Itoa(i)+"]", false)
			}
		}
	}
	walk(&v, "", false)
	return keys, strs
}

// tomlString is a decoded string value of a TOML file, at the key path key.
type tomlString struct {
	value, key string
}

// tomlSecrets is jsonSecrets for a TOML document: the key paths, such as
// providers[0].api_key, of the string values that look like credentials,
// found in tables, arrays of tables, arrays and inline tables at any depth,
// and every decoded string value. The error, for a document that does not
// parse, is not safe to print.
func tomlSecrets(data []byte) ([]string, []tomlString, error) {
	var doc map[string]any
	if _, err := toml.Decode(string(data), &doc); err != nil {
		return nil, nil, fmt.Errorf("decode TOML: %w", err)
	}
	var keys []string
	var strs []tomlString
	var walk func(v any, at string, values bool)
	walk = func(v any, at string, values bool) {
		switch t := v.(type) {
		case string:
			strs = append(strs, tomlString{value: t, key: at})
		case map[string]any:
			for _, name := range slices.Sorted(maps.Keys(t)) {
				key := strings.TrimPrefix(at+"."+name, ".")
				if s, ok := t[name].(string); ok && literalSecret(name, s, values) {
					keys = append(keys, key)
				}
				walk(t[name], key, slices.Contains(secretValueObjects, strings.ToLower(name)))
			}
		case []map[string]any:
			for i, e := range t {
				walk(e, at+"["+strconv.Itoa(i)+"]", false)
			}
		case []any:
			for i, e := range t {
				walk(e, at+"["+strconv.Itoa(i)+"]", false)
			}
		}
	}
	walk(doc, "", false)
	return keys, strs, nil
}

// literalSecret reports whether the string value of the key name is a
// literal credential: the key is named like a secret, or values is set
// because it sits in a headers or env object and the value is not a path or
// URL, and the value is shaped like a credential.
func literalSecret(name, value string, values bool) bool {
	return (secretKeyName(name) || values && !plainValue(value)) && looksLikeSecret(stripAuthScheme(value))
}

// secretValueObjects are the names of JSON objects whose values are checked
// whatever their keys are called.
var secretValueObjects = []string{"headers", "extra_headers", "env", "environment"}

// plainValue reports whether a value of a headers or env object is a path
// or a URL without credentials, which is not a secret. URLs with a password
// are found by the token formats.
func plainValue(s string) bool {
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~") || strings.HasPrefix(s, ".") || strings.Contains(s, "://")
}

// secretKeyNames are names of keys that hold secrets, in lower case
// without separators.
var secretKeyNames = []string{"apikey", "token", "password", "passwd", "secret", "authorization", "cookie", "privatekey", "clientsecret", "accesskey", "secretkey"}

// secretKeySuffix matches key names that end in a secret word after a
// separator, such as OPENAI_API_KEY, GITHUB_PAT or x-auth-token.
var secretKeySuffix = regexp.MustCompile(`(?i)[_-](key|token|secret|password|pat)$`)

// secretKeyName reports whether a key named name holds a secret, such as
// apiKey, api_key, accessToken, password or ANTHROPIC_API_KEY.
func secretKeyName(name string) bool {
	n := strings.ToLower(strings.NewReplacer("_", "", "-", "", ".", "").Replace(name))
	return slices.Contains(secretKeyNames, n) || secretKeySuffix.MatchString(name) ||
		strings.HasSuffix(n, "apikey") || strings.HasSuffix(n, "token") ||
		strings.HasSuffix(n, "secret") || strings.HasSuffix(n, "password")
}

// stripAuthScheme returns an HTTP authorization value without its Bearer,
// Basic or token scheme.
func stripAuthScheme(s string) string {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(s), " ")
	if ok && slices.Contains([]string{"bearer", "basic", "token"}, strings.ToLower(scheme)) {
		return strings.TrimSpace(rest)
	}
	return s
}

// envVarName matches an environment variable name, which some agents
// accept in place of a key and read the key from.
var envVarName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// looksLikeSecret reports whether a literal value has the shape of a
// credential: at least 8 characters without spaces, with letters and
// digits. References that the agent resolves, such as {env:NAME},
// {file:path}, ${NAME}, $NAME, !command or a bare variable name, and
// placeholders such as your-api-key-here do not.
func looksLikeSecret(s string) bool {
	if len(s) < 8 || strings.ContainsAny(s, " \t\n") || strings.HasPrefix(s, "$") || strings.HasPrefix(s, "!") ||
		strings.Contains(s, "{env:") || strings.Contains(s, "{file:") || strings.Contains(s, "${") || envVarName.MatchString(s) {
		return false
	}
	return strings.ContainsFunc(s, unicode.IsLetter) && strings.ContainsFunc(s, unicode.IsDigit)
}

// tokenRule is a token format found in any copied file.
type tokenRule struct {
	name string
	re   *regexp.Regexp
	// shaped, when set, is the submatch that must look like a secret.
	shaped int
}

// matchTokens calls fn with the offset and rule name of each token format
// in data.
func matchTokens(data []byte, fn func(at int, rule string)) {
	for _, r := range tokenRules {
		for _, m := range r.re.FindAllSubmatchIndex(data, -1) {
			if r.shaped == 0 || looksLikeSecret(string(data[m[2*r.shaped]:m[2*r.shaped+1]])) {
				fn(m[0], r.name)
			}
		}
	}
}

// tokenRules are the token formats of common credentials. A private key
// counts only with its encoded body, on the next lines or after \n escapes
// in a JSON string, so a documented header alone does not.
var tokenRules = []tokenRule{
	{name: "private key", re: regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----(?:\s|\\n)*(?:[A-Za-z0-9-]+: [^\n\\]*(?:\s|\\n)+)*[A-Za-z0-9+/=]{40,}`)},
	{name: "Anthropic API key", re: regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{name: "OpenAI API key", re: regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?([A-Za-z0-9_-]{20,})`), shaped: 1},
	{name: "GitHub token", re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})`)},
	{name: "GitLab token", re: regexp.MustCompile(`\bgl(?:pat|dt|rt|ptt|ft)-[A-Za-z0-9_-]{20,}`)},
	{name: "Slack token", re: regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`)},
	{name: "AWS access key ID", re: regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{name: "Google API key", re: regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}`)},
	{name: "bearer token", re: regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/-]+=*)`), shaped: 1},
	{name: "password in a URL", re: regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/:@'"<>]+:([^\s/@'"<>]+)@`), shaped: 1},
}

// secretsFoundError returns the error that blocks the start of ws because
// of findings, with what to change for each kind of finding.
func secretsFoundError(ws *workspace.Resolved, home string, findings []secretFinding) error {
	var b strings.Builder
	fmt.Fprintf(&b, "workspace %q: the host configuration that jailoc copies into the VM holds what looks like secrets, so jailoc did not copy it:\n", ws.Name)
	agentFound, gitFound, viaFound := false, false, false
	for _, f := range findings {
		loc := displayHome(f.file, home)
		if f.line > 0 {
			loc += ":" + strconv.Itoa(f.line)
		}
		fmt.Fprintf(&b, "  %s: %s\n", loc, f.what)
		if f.via != "" {
			fmt.Fprintf(&b, "    (copied because %s names it)\n", displayHome(f.via, home))
			viaFound = true
		}
		agentFound = agentFound || !f.git
		gitFound = gitFound || f.git
	}
	table := "workspaces." + ws.Name
	if agentFound {
		name := ws.Agent.Name
		fmt.Fprintf(&b, "\nFix each agent configuration file above (import_agent_config) in one of these ways:\n")
		fmt.Fprintf(&b, "  - Keep the secret out of the file: store it as a jailoc secret, for example\n")
		fmt.Fprintf(&b, "        [%s.secrets.env.API_KEY]\n        from_env = \"API_KEY\"   # or from_file = \"~/.secrets/api-key\", from_command = \"pass show api-key\"\n", table)
		fmt.Fprintf(&b, "    and replace the value in the file with a reference the agent resolves from the environment,\n")
		fmt.Fprintf(&b, "    such as \"{env:API_KEY}\" in OpenCode or the variable name where the agent accepts one.\n")
		if keep := importConfigWithout(ws, home, findings); len(keep) > 0 {
			fmt.Fprintf(&b, "  - Leave the files out: list the configuration to copy with import_config; without them it is\n")
			fmt.Fprintf(&b, "        [%s.agents.%s]\n        import_config = %s\n        import_config_extra = []\n", table, name, tomlList(keep))
		}
		if viaFound {
			fmt.Fprintf(&b, "  - Stop naming a file: remove the reference from the file that names it, such as an instructions\n")
			fmt.Fprintf(&b, "    entry, a {file:...} prompt, an @path import or a hook command, or leave that file out with import_config.\n")
		}
		fmt.Fprintf(&b, "  - Stop importing the agent configuration: set import_agent_config = false in [%s].\n", table)
		if spec := firstAgentSnapshot(findings, home); spec != "" {
			fmt.Fprintf(&b, "  - Copy a file anyway, if the value is not a secret: name it in snapshots, which jailoc does not check:\n")
			fmt.Fprintf(&b, "        [%s]\n        snapshots = [%s]\n", table, strconv.Quote(spec))
		}
	}
	if gitFound {
		fmt.Fprintf(&b, "\nFix each Git configuration file above (git_config) in one of these ways:\n")
		if keep, ok := gitConfigKeysWithout(ws.GitConfigKeys, findings); ok {
			fmt.Fprintf(&b, "  - Leave the variables out: list the Git variables to copy with git_config_keys; without them it is\n")
			fmt.Fprintf(&b, "        [%s]\n        git_config_keys = %s\n", table, tomlList(keep))
		} else {
			fmt.Fprintf(&b, "  - Leave the files out: list the Git variables to copy with git_config_keys, without the variable\n")
			fmt.Fprintf(&b, "    that names the file, such as core.excludesFile; the list in use is\n")
			fmt.Fprintf(&b, "        [%s]\n        git_config_keys = %s\n", table, tomlList(ws.GitConfigKeys))
		}
		fmt.Fprintf(&b, "  - Keep the credential out of the Git configuration: use a credential helper on the host, and pass\n")
		fmt.Fprintf(&b, "    tokens the VM needs as [%s.secrets.env.<NAME>] secrets.\n", table)
		fmt.Fprintf(&b, "  - Stop copying the Git configuration: set git_config = false in [%s].\n", table)
	}
	fmt.Fprintf(&b, "\nThen run the command again.")
	return fmt.Errorf("%s", b.String())
}

// importConfigWithout returns the import_config entries of the workspace
// agent's configuration without the entries that hold a file with an agent
// finding or the file that names it, which would copy it again.
func importConfigWithout(ws *workspace.Resolved, home string, findings []secretFinding) []string {
	var out []string
	for _, cf := range ws.Agent.ConfigFiles {
		entries := []string{cf.Path}
		if cf.Include != nil {
			entries = entries[:0]
			for _, e := range cf.Include {
				entries = append(entries, cf.Path+"/"+e)
			}
		}
		for _, e := range entries {
			holds := func(file string) bool {
				rel, ok := strings.CutPrefix(displayHome(file, home), "~/")
				included, _ := agent.IncludeMatch([]string{e}, rel)
				return ok && included
			}
			if !slices.ContainsFunc(findings, func(f secretFinding) bool {
				return !f.git && (holds(f.file) || f.via != "" && holds(f.via))
			}) {
				out = append(out, "~/"+e)
			}
		}
	}
	return out
}

// firstAgentSnapshot returns the snapshots entry, host:guest written
// ~/..., that copies the first file under the home directory with an agent
// finding to its guest path, or "" when there is none.
func firstAgentSnapshot(findings []secretFinding, home string) string {
	for _, f := range findings {
		p := displayHome(f.file, home)
		if f.git || !strings.HasPrefix(p, "~/") {
			continue
		}
		if dest := displayHome(f.dest, guestHome); strings.HasPrefix(dest, "~/") {
			return p + ":" + dest
		}
		return p + ":" + p
	}
	return ""
}

// gitConfigKeysWithout returns the git_config_keys patterns that allow
// none of the Git variables of the Git configuration findings, and whether
// every Git finding names a variable.
func gitConfigKeysWithout(keys []string, findings []secretFinding) ([]string, bool) {
	var found []secretFinding
	for _, f := range findings {
		if f.git {
			if f.key == "" {
				return nil, false
			}
			found = append(found, f)
		}
	}
	return slices.DeleteFunc(slices.Clone(keys), func(p string) bool {
		return slices.ContainsFunc(found, func(f secretFinding) bool {
			return config.GitConfigKeyAllowed([]string{p}, f.section, f.key)
		})
	}), true
}

// tomlList writes items as a TOML array of strings, one item per line when
// there are more than three, indented for the fix hints.
func tomlList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = strconv.Quote(s)
	}
	if len(q) <= 3 {
		return "[" + strings.Join(q, ", ") + "]"
	}
	return "[\n            " + strings.Join(q, ",\n            ") + ",\n        ]"
}

// displayHome returns p with the home directory written as ~.
func displayHome(p, home string) string {
	if rest, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok && home != "" {
		return "~/" + filepath.ToSlash(rest)
	}
	return p
}
