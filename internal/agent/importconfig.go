package agent

import (
	"fmt"
	"path"
	"strings"
)

// IncludeMatch reports how rel, a path relative to a configuration
// directory, relates to its Include patterns: included when a pattern matches
// rel or a directory above it, and inside when rel is a directory above an
// entry that a pattern may match, so a copy must walk into it.
func IncludeMatch(include []string, rel string) (included, inside bool) {
	names := strings.Split(rel, "/")
	for _, p := range include {
		patterns := strings.Split(p, "/")
		n := min(len(patterns), len(names))
		if !matchElems(patterns[:n], names[:n]) {
			continue
		}
		if len(patterns) <= len(names) {
			return true, false
		}
		inside = true
	}
	return false, inside
}

// Includes reports whether the copy of cf holds rel, an entry of the
// directory relative to it.
func (cf ConfigFile) Includes(rel string) bool {
	if cf.Include == nil {
		return true
	}
	included, _ := IncludeMatch(cf.Include, rel)
	return included
}

// matchElems reports whether every path element in names matches the
// pattern at the same index. Invalid patterns match nothing.
func matchElems(patterns, names []string) bool {
	for i, p := range patterns {
		if ok, _ := path.Match(p, names[i]); !ok {
			return false
		}
	}
	return true
}

// WithImportConfig returns h with its ConfigFiles narrowed to entries, the
// import_config setting: paths under the home directory, written ~/..., whose
// elements are path.Match patterns. An entry that names or matches a
// configuration file of h, or a directory above one, imports the whole file
// or directory; an entry inside a configuration directory imports that part
// of it. Nil entries keep the built-in ConfigFiles; an empty list imports
// nothing. An entry outside every configuration file of h is an error.
func (h Harness) WithImportConfig(entries []string) (Harness, error) {
	if entries == nil {
		return h, nil
	}
	split := make([][]string, len(entries))
	for i, e := range entries {
		rel, ok := strings.CutPrefix(e, "~/")
		if !ok || rel == "" || path.Clean(rel) != rel || strings.HasPrefix(rel, "../") || rel == ".." {
			return Harness{}, fmt.Errorf("import_config: invalid entry %q: must be a path under the home directory written ~/..., such as ~/%s", e, h.ConfigFiles[0].Path)
		}
		for _, p := range strings.Split(rel, "/") {
			if _, err := path.Match(p, ""); err != nil || p == ".." {
				return Harness{}, fmt.Errorf("import_config: invalid entry %q: %q is not a valid path element or pattern", e, p)
			}
		}
		split[i] = strings.Split(rel, "/")
	}
	matched := make([]bool, len(entries))
	out := []ConfigFile{}
	for _, cf := range h.ConfigFiles {
		names := strings.Split(cf.Path, "/")
		whole := false
		var include []string
		for i, patterns := range split {
			n := min(len(patterns), len(names))
			if !matchElems(patterns[:n], names[:n]) {
				continue
			}
			matched[i] = true
			if len(patterns) <= len(names) {
				whole = true
			} else {
				include = append(include, strings.Join(patterns[len(names):], "/"))
			}
		}
		switch {
		case whole:
			cf.Include = nil
		case include != nil:
			cf.Include = include
		default:
			continue
		}
		out = append(out, cf)
	}
	for i, e := range entries {
		if !matched[i] {
			roots := make([]string, len(h.ConfigFiles))
			for j, cf := range h.ConfigFiles {
				roots[j] = "~/" + cf.Path
			}
			return Harness{}, fmt.Errorf("import_config: %q is not part of the configuration that jailoc imports for agent %s; entries must name or lie inside one of %s", e, h.Name, strings.Join(roots, ", "))
		}
	}
	h.ConfigFiles = out
	return h, nil
}
