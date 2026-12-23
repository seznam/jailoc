package agent

import (
	"cmp"
	"regexp"
	"strings"

	goversion "github.com/hashicorp/go-version"
)

// pypiVersionRe matches a public PEP 440 version in normalized form.
var pypiVersionRe = regexp.MustCompile(`^(?:([0-9]+)!)?([0-9]+(?:\.[0-9]+)*)(?:(a|b|rc)([0-9]+))?(?:\.post([0-9]+))?(?:\.dev([0-9]+))?$`)

// CompareVersions orders versions a and b of the agent: -1 when a is older,
// 0 when equal, 1 when a is newer. A Python package agent compares PEP 440
// versions (epochs, post and dev releases), other agents semantic versions.
// ok is false when either version cannot be parsed.
func (h Harness) CompareVersions(a, b string) (order int, ok bool) {
	if h.PyPI != nil {
		return comparePyPIVersions(a, b)
	}
	av, err := goversion.NewVersion(a)
	if err != nil {
		return 0, false
	}
	bv, err := goversion.NewVersion(b)
	if err != nil {
		return 0, false
	}
	return av.Compare(bv), true
}

// pyVersion is a parsed PEP 440 version. Numbers stay decimal strings so a
// segment of any length compares without overflow.
type pyVersion struct {
	epoch   string
	release []string
	pre     string // "a", "b", "rc" or ""
	preNum  string
	post    *string
	dev     *string
}

func parsePyPIVersion(s string) (pyVersion, bool) {
	m := pypiVersionRe.FindStringSubmatch(s)
	if m == nil {
		return pyVersion{}, false
	}
	v := pyVersion{epoch: m[1], release: strings.Split(m[2], "."), pre: m[3], preNum: m[4]}
	if m[5] != "" {
		v.post = &m[5]
	}
	if m[6] != "" {
		v.dev = &m[6]
	}
	return v, true
}

func comparePyPIVersions(a, b string) (int, bool) {
	av, ok := parsePyPIVersion(a)
	if !ok {
		return 0, false
	}
	bv, ok := parsePyPIVersion(b)
	if !ok {
		return 0, false
	}
	return cmp.Or(
		compareDecimal(av.epoch, bv.epoch),
		compareRelease(av.release, bv.release),
		cmp.Compare(av.preRank(), bv.preRank()),
		compareDecimal(av.preNum, bv.preNum),
		compareOptional(av.post, bv.post, -1),
		compareOptional(av.dev, bv.dev, 1),
	), true
}

// preRank places the pre-release phase: a dev release of a final version
// sorts before its pre-releases, a final version after them.
func (v pyVersion) preRank() int {
	switch v.pre {
	case "a":
		return 1
	case "b":
		return 2
	case "rc":
		return 3
	}
	if v.post == nil && v.dev != nil {
		return 0
	}
	return 4
}

// compareDecimal compares non-negative decimal strings; empty is zero.
func compareDecimal(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

// compareRelease compares release segments, a missing one counting as zero.
func compareRelease(a, b []string) int {
	for i := range max(len(a), len(b)) {
		var x, y string
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if c := compareDecimal(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// compareOptional compares optional numbers; an absent one sorts as absent
// does (-1 before every number, 1 after every number).
func compareOptional(a, b *string, absent int) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return absent
	case b == nil:
		return -absent
	}
	return compareDecimal(*a, *b)
}
