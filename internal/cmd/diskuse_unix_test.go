//go:build darwin || linux

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/guest"
)

func TestParseGuestDu(t *testing.T) {
	t.Parallel()
	got, err := parseGuestDu([]byte(`{"filesystems":{"cache":{"capacity_bytes":3,"used_bytes":2,"available_bytes":1},"tmp":{"capacity_bytes":5,"used_bytes":1,"available_bytes":4}},"cache":[{"name":"go-mod","allocated_bytes":7}]}` + "\n"))
	if err != nil {
		t.Fatalf("parseGuestDu: %v", err)
	}
	if len(got.Filesystems) != 2 || got.Filesystems["cache"] != (guest.TmpUsage{CapacityBytes: 3, UsedBytes: 2, AvailableBytes: 1}) {
		t.Errorf("filesystems = %+v", got.Filesystems)
	}
	if len(got.Cache) != 1 || got.Cache[0] != (guest.DuEntry{Name: "go-mod", AllocatedBytes: 7}) {
		t.Errorf("cache = %+v", got.Cache)
	}

	const fs = `{"capacity_bytes":3,"used_bytes":2,"available_bytes":1}`
	many := make([]string, guest.DuMaxEntries+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"name":"e%d","allocated_bytes":1}`, i)
	}
	tests := []struct {
		name string
		in   string
	}{
		{"empty", ``},
		{"null", `null`},
		{"missing filesystems", `{"cache":[]}`},
		{"missing cache", `{"filesystems":{}}`},
		{"unknown file system", `{"filesystems":{"root":` + fs + `},"cache":[]}`},
		{"invalid usage", `{"filesystems":{"tmp":{"capacity_bytes":1,"used_bytes":2,"available_bytes":0}},"cache":[]}`},
		{"too many entries", `{"filesystems":{},"cache":[` + strings.Join(many, ",") + `]}`},
		{"entry without size", `{"filesystems":{},"cache":[{"name":"x"}]}`},
		{"entry without name", `{"filesystems":{},"cache":[{"allocated_bytes":1}]}`},
		{"empty name", `{"filesystems":{},"cache":[{"name":"","allocated_bytes":1}]}`},
		{"dot dot name", `{"filesystems":{},"cache":[{"name":"..","allocated_bytes":1}]}`},
		{"name with slash", `{"filesystems":{},"cache":[{"name":"a/b","allocated_bytes":1}]}`},
		{"negative size", `{"filesystems":{},"cache":[{"name":"x","allocated_bytes":-1}]}`},
		{"trailing data", `{"filesystems":{},"cache":[]}{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got, err := parseGuestDu([]byte(tt.in)); err == nil {
				t.Errorf("parseGuestDu(%q) = %+v, want error", tt.in, got)
			}
		})
	}
}

func TestMeasureParts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name string, size int) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	small := write("small", 10)
	big := write("big", 100<<10)
	write("rest", 20)

	parts, total, err := measureParts([]diskPart{
		{Name: "small", paths: []string{small}},
		{Name: "big", paths: []string{big}},
		{Name: "missing", paths: []string{filepath.Join(dir, "missing")}},
	}, dir)
	if err != nil {
		t.Fatalf("measureParts: %v", err)
	}
	var names []string
	for _, p := range parts {
		names = append(names, p.Name)
	}
	if got := strings.Join(names, ","); got != "big,small,missing,other" {
		t.Errorf("part order = %s, want big,small,missing,other", got)
	}
	if parts[0].Apparent != 100<<10 || parts[1].Apparent != 10 || parts[2].Apparent != 0 {
		t.Errorf("part sizes = %+v", parts)
	}
	if total.Apparent < 100<<10+30 {
		t.Errorf("total apparent = %d, want at least the three files", total.Apparent)
	}
	if other := parts[3]; other.Apparent != total.Apparent-(100<<10+10) {
		t.Errorf("other = %d, want total %d minus the parts", other.Apparent, total.Apparent)
	}
}

func TestLegacyHomes(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	// A glob of "home[1]/legacy-home*" would match in "home1" instead.
	stateDir := filepath.Join(base, "home[1]")
	decoy := filepath.Join(base, "home1")
	for _, dir := range []string{
		filepath.Join(stateDir, "legacy-home"),
		filepath.Join(stateDir, "legacy-home-2"),
		filepath.Join(stateDir, "microvm"),
		filepath.Join(decoy, "legacy-home"),
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	got, err := legacyHomes(stateDir)
	if err != nil {
		t.Fatalf("legacyHomes: %v", err)
	}
	want := []string{filepath.Join(stateDir, "legacy-home"), filepath.Join(stateDir, "legacy-home-2")}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("legacyHomes = %v, want %v", got, want)
	}

	got, err = legacyHomes(filepath.Join(base, "missing"))
	if err != nil || got != nil {
		t.Fatalf("legacyHomes(missing) = %v, %v, want nil, nil", got, err)
	}
}
