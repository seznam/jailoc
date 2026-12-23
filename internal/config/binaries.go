package config

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// maxBinaryNameLen is the longest file name Linux filesystems accept.
const maxBinaryNameLen = 255

// binaryHashPrefix starts every normalized Binary.Hash.
const binaryHashPrefix = "sha256:"

// validBinaryName is a single safe file name: no separators, no leading dot
// (hidden or "."/".."), no leading dash (option-like), no whitespace.
var validBinaryName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`)

// Binary is a [[<scope>.binaries]] entry: an https download installed into
// /usr/local/bin of the guest after its sha256 digest is verified. With
// Extract set, the download is an archive and Extract is the path of the
// file inside it. A workspace entry with an empty URL and only Name set
// removes the defaults entry of that name.
type Binary struct {
	// URL is the https download location, without user info.
	URL string `toml:"url"`
	// Hash is the sha256 digest of the download, "sha256:<64 hex>"; the hex
	// is case-insensitive.
	Hash string `toml:"hash,omitempty"`
	// Name is the file name under /usr/local/bin. Unset, it is the basename
	// of Extract, else of the URL path.
	Name string `toml:"name,omitempty"`
	// Extract is the clean relative path of the file inside an archive.
	Extract string `toml:"extract,omitempty"`
}

// ResolveBinaries merges the binaries of a workspace over the defaults and
// returns them validated, with Name set and Hash normalized to
// "sha256:<64 lowercase hex>". A workspace entry replaces the defaults entry
// of the same name in place; a workspace removal drops it; other workspace
// entries follow the defaults. The inputs are not modified.
func ResolveBinaries(defaults, workspace []Binary) ([]Binary, error) {
	d, err := validateBinaries(defaults, false)
	if err != nil {
		return nil, fmt.Errorf("defaults: %w", err)
	}
	w, err := validateBinaries(workspace, true)
	if err != nil {
		return nil, err
	}
	removed := make(map[string]bool, len(w))
	for _, b := range w {
		if b.URL == "" {
			removed[b.Name] = true
		}
	}
	var out []Binary
	index := make(map[string]int, len(d)+len(w))
	for _, b := range d {
		if removed[b.Name] {
			continue
		}
		index[b.Name] = len(out)
		out = append(out, b)
	}
	for _, b := range w {
		if b.URL == "" {
			continue
		}
		if i, ok := index[b.Name]; ok {
			out[i] = b
			continue
		}
		index[b.Name] = len(out)
		out = append(out, b)
	}
	return out, nil
}

// validateBinaries validates and normalizes the binaries of one scope and
// rejects duplicate names within it. Removal entries, which only a workspace
// may hold when allowRemoval is set, are returned as {Name}.
func validateBinaries(list []Binary, allowRemoval bool) ([]Binary, error) {
	out := make([]Binary, 0, len(list))
	seen := make(map[string]bool, len(list))
	for i, b := range list {
		n, err := resolveBinary(b, allowRemoval)
		if err != nil {
			return nil, fmt.Errorf("binaries[%d]: %w", i, err)
		}
		if seen[n.Name] {
			return nil, fmt.Errorf("duplicate binary name %q", n.Name)
		}
		seen[n.Name] = true
		out = append(out, n)
	}
	return out, nil
}

func resolveBinary(b Binary, allowRemoval bool) (Binary, error) {
	if b.URL == "" {
		return resolveBinaryRemoval(b, allowRemoval)
	}
	if err := validateBinaryURL(b.URL); err != nil {
		return Binary{}, err
	}
	hash, err := normalizeBinaryHash(b.Hash)
	if err != nil {
		return Binary{}, err
	}
	if b.Extract != "" {
		if err := validateBinaryExtract(b.Extract); err != nil {
			return Binary{}, err
		}
	}
	name := b.Name
	if name != "" {
		if err := validateBinaryName(name); err != nil {
			return Binary{}, err
		}
		return Binary{URL: b.URL, Hash: hash, Name: name, Extract: b.Extract}, nil
	}
	if name = defaultBinaryName(b); name == "" {
		return Binary{}, fmt.Errorf("binary url has no file name: set name")
	}
	if reason := binaryNameProblem(name); reason != "" {
		return Binary{}, fmt.Errorf("binary name derived from the url or extract is invalid (%s): set name", reason)
	}
	return Binary{URL: b.URL, Hash: hash, Name: name, Extract: b.Extract}, nil
}

func resolveBinaryRemoval(b Binary, allowRemoval bool) (Binary, error) {
	if b.Name == "" {
		return Binary{}, fmt.Errorf("binary has no url")
	}
	if !allowRemoval {
		return Binary{}, fmt.Errorf("binary %q has no url; only a workspace can remove a binary", b.Name)
	}
	if b.Hash != "" || b.Extract != "" {
		return Binary{}, fmt.Errorf("binary removal %q takes a name only, without hash or extract", b.Name)
	}
	if err := validateBinaryName(b.Name); err != nil {
		return Binary{}, err
	}
	return Binary{Name: b.Name}, nil
}

// validateBinaryURL accepts an https URL with a host and no user info. Its
// errors never repeat the URL, which may carry a signed query.
func validateBinaryURL(raw string) error {
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("invalid binary url: contains whitespace or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid binary url: not a valid URL")
	}
	switch {
	case u.Scheme != "https" || u.Opaque != "":
		return fmt.Errorf("invalid binary url: must be an https URL")
	case u.Hostname() == "":
		return fmt.Errorf("invalid binary url: missing host")
	case u.User != nil:
		return fmt.Errorf("invalid binary url: must not contain user info")
	}
	return nil
}

// normalizeBinaryHash returns h as "sha256:<64 lowercase hex>".
func normalizeBinaryHash(h string) (string, error) {
	digest, ok := strings.CutPrefix(h, binaryHashPrefix)
	if b, err := hex.DecodeString(digest); !ok || err != nil || len(b) != 32 {
		return "", fmt.Errorf("invalid hash %q: must be a sha256 digest, \"sha256:\" followed by 64 hex characters", h)
	}
	return binaryHashPrefix + strings.ToLower(digest), nil
}

// validateBinaryExtract accepts a clean relative path inside an archive:
// the path is unchanged by path.Clean, does not climb out and is not ".".
func validateBinaryExtract(e string) error {
	bad := e == "." || e == ".." || strings.HasPrefix(e, "../") || path.IsAbs(e) || path.Clean(e) != e ||
		strings.ContainsFunc(e, func(r rune) bool { return r == '\\' || unicode.IsControl(r) })
	if bad {
		return fmt.Errorf("invalid binary extract %q: must be a clean relative path inside the archive", e)
	}
	return nil
}

// defaultBinaryName is the basename of Extract, else of the URL path; empty
// when the URL path names no file.
func defaultBinaryName(b Binary) string {
	if b.Extract != "" {
		return path.Base(b.Extract)
	}
	u, err := url.Parse(b.URL)
	if err != nil || u.Path == "" || strings.HasSuffix(u.Path, "/") {
		return ""
	}
	return path.Base(u.Path)
}

func validateBinaryName(name string) error {
	if reason := binaryNameProblem(name); reason != "" {
		return fmt.Errorf("invalid binary name %q: %s", name, reason)
	}
	return nil
}

// binaryNameProblem says why name cannot be a file under /usr/local/bin, or
// returns "" when it can. The reason does not repeat the name.
func binaryNameProblem(name string) string {
	switch {
	case len(name) > maxBinaryNameLen || !validBinaryName.MatchString(name):
		return fmt.Sprintf("must be a file name of letters, digits, \".\", \"_\", \"+\" and \"-\", starting with a letter, digit or \"_\", up to %d characters", maxBinaryNameLen)
	case name == "xdg-open":
		return "xdg-open is reserved by jailoc"
	}
	return ""
}
