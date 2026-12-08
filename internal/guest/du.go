package guest

import (
	"cmp"
	"slices"
)

// DuMaxEntries bounds DuReport.Cache.
const DuMaxEntries = 20

// DuReport is the output of "jailoc-guest du".
type DuReport struct {
	// Filesystems maps "cache", "tmp" and, when Docker's data directory is
	// a mount of its own, "docker" to the usage of ~/.cache, /tmp and
	// /var/lib/docker.
	Filesystems map[string]TmpUsage `json:"filesystems"`
	// Cache lists the largest entries directly under ~/.cache, largest
	// first, at most DuMaxEntries.
	Cache []DuEntry `json:"cache"`
}

// DuEntry is a file or directory and the bytes its blocks take.
type DuEntry struct {
	Name           string `json:"name"`
	AllocatedBytes uint64 `json:"allocated_bytes"`
}

// largestEntries sorts entries largest first, by name on ties, and keeps
// at most n.
func largestEntries(entries []DuEntry, n int) []DuEntry {
	slices.SortFunc(entries, func(a, b DuEntry) int {
		if c := cmp.Compare(b.AllocatedBytes, a.AllocatedBytes); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return entries[:min(len(entries), n)]
}
