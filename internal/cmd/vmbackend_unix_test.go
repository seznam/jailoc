//go:build darwin || linux

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/logging"
	"github.com/seznam/jailoc/internal/netbroker"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

func TestVMMemoryMiB(t *testing.T) {
	t.Parallel()
	tests := []struct {
		limit   string
		want    uint32
		wantErr bool
	}{
		{limit: "4g", want: 4096},
		{limit: "512m", want: 512},
		{limit: "1536M", want: 1536},
		{limit: "1k", wantErr: true},
		{limit: "511m", wantErr: true},
		{limit: "1073741824", want: 1024},
		{limit: "", wantErr: true},
		{limit: "0g", wantErr: true},
		{limit: "g", wantErr: true},
		{limit: "99999999g", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.limit, func(t *testing.T) {
			t.Parallel()
			got, err := vmMemoryMiB(tt.limit)
			if (err != nil) != tt.wantErr {
				t.Fatalf("vmMemoryMiB(%q) error = %v, wantErr %v", tt.limit, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Fatalf("vmMemoryMiB(%q) = %d, want %d", tt.limit, got, tt.want)
			}
		})
	}
}

func TestVMDockerDiskSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		size    string
		want    int64
		wantErr bool
	}{
		{size: "20g", want: 20 << 30},
		{size: "100G", want: 100 << 30},
		{size: "1024m", want: 1 << 30},
		{size: "1048577k", want: 1<<30 + 1<<20},
		{size: "1073741824", want: 1 << 30},
		{size: "1023m", wantErr: true},
		{size: "", wantErr: true},
		{size: "0g", wantErr: true},
		{size: "g", wantErr: true},
		{size: "9999999999999g", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.size, func(t *testing.T) {
			t.Parallel()
			got, err := vmDockerDiskSize(tt.size)
			if (err != nil) != tt.wantErr {
				t.Fatalf("vmDockerDiskSize(%q) error = %v, wantErr %v", tt.size, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Fatalf("vmDockerDiskSize(%q) = %d, want %d", tt.size, got, tt.want)
			}
		})
	}
}

func TestVMPolicy(t *testing.T) {
	t.Parallel()
	ws := &workspace.Resolved{
		Name:          "w",
		DNSUpstream:   "9.9.9.9",
		InternalZones: []string{"internal.example.com"},
		NetworkRules: []config.NetworkRule{
			{Name: "no-paste", Deny: []string{"pastebin.com", "*.ngrok.io"}},
			{Name: "db", Allow: []string{"10.1.0.5/16", "192.168.1.10"}, Proto: "tcp", Ports: []config.RulePort{" 5432 ", "8000 - 8100"}},
			{Name: "dev-deps", Allow: []string{"github.com", "registry.npmjs.org"}},
			{Name: "agent", Allow: []string{"api.anthropic.com"}, Proto: "tcp", Ports: []config.RulePort{"443"}},
		},
	}
	data, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	var got struct {
		DNS           string   `json:"dns"`
		Deny          []vmRule `json:"deny"`
		Allow         []vmRule `json:"allow"`
		InternalZones []string `json:"internal_zones"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	if !slices.Equal(got.InternalZones, []string{"internal.example.com"}) {
		t.Fatalf("internal_zones = %v, want [internal.example.com]", got.InternalZones)
	}
	if got.DNS != "9.9.9.9" {
		t.Fatalf("dns = %q, want 9.9.9.9", got.DNS)
	}
	if len(got.Deny) != 1 || got.Deny[0].Name != "no-paste" || !slices.Equal(got.Deny[0].Names, []string{"pastebin.com", "*.ngrok.io"}) {
		t.Fatalf("deny = %+v", got.Deny)
	}
	if len(got.Allow) != 3 {
		t.Fatalf("allow = %+v, want 3 rules", got.Allow)
	}
	if !slices.Equal(got.Allow[0].CIDRs, []string{"10.1.0.0/16", "192.168.1.10/32"}) || !slices.Equal(got.Allow[0].Ports, []string{"5432", "8000-8100"}) {
		t.Fatalf("allow[0] = %+v", got.Allow[0])
	}
	if got.Allow[1].Name != "dev-deps" || !slices.Contains(got.Allow[1].Names, "registry.npmjs.org") {
		t.Fatalf("allow[1] = %+v", got.Allow[1])
	}
	if got.Allow[2].Name != "agent" || !slices.Equal(got.Allow[2].Names, []string{"api.anthropic.com"}) {
		t.Fatalf("allow[2] = %+v", got.Allow[2])
	}
}

func TestVMPolicyLegacyFallback(t *testing.T) {
	t.Parallel()
	ws := &workspace.Resolved{
		Name:            "w",
		DNSUpstream:     "10.0.0.53",
		AllowedNetworks: []string{"10.1.0.0/16", "fd00::/8"},
		AllowedHosts:    []string{"192.168.1.10", "fd12::7"},
		DNSBlockedZones: []string{"corp.example"},
	}
	data, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	var got struct {
		DNS   string   `json:"dns"`
		Deny  []vmRule `json:"deny"`
		Allow []vmRule `json:"allow"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	if got.DNS != "10.0.0.53" || len(got.Deny) != 1 || !slices.Equal(got.Deny[0].Names, []string{"corp.example", "*.corp.example"}) {
		t.Fatalf("legacy policy deny/dns = %s", data)
	}
	if len(got.Allow) != 2 || !slices.Equal(got.Allow[0].CIDRs, []string{"192.168.1.10/32", "fd12::7/128"}) {
		t.Fatalf("legacy policy allow = %+v", got.Allow)
	}
}

// fakeResolver answers legacy host lookups from maps; a missing name fails.
type fakeResolver struct {
	ips    map[string]string
	cnames map[string]string
	looked []string
}

func (r *fakeResolver) LookupIP(_ context.Context, _, host string) ([]net.IP, error) {
	r.looked = append(r.looked, host)
	if ip, ok := r.ips[host]; ok {
		return []net.IP{net.ParseIP(ip)}, nil
	}
	return nil, fmt.Errorf("no such host %s", host)
}

func (r *fakeResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	if c, ok := r.cnames[host]; ok {
		return c, nil
	}
	if _, ok := r.ips[host]; ok {
		return host + ".", nil
	}
	return "", fmt.Errorf("no such host %s", host)
}

// TestVMPolicyLegacyHostsOpenNoResolvedCIDRs checks that legacy
// allowed_hosts names never become CIDR rules from host resolution, even when
// an internal-looking name is an alias of a rebinding name: only explicit IPs
// become CIDRs. Not parallel: it replaces hostResolver.
func TestVMPolicyLegacyHostsOpenNoResolvedCIDRs(t *testing.T) {
	fake := &fakeResolver{
		ips:    map[string]string{"10-0-0-5.nip.io": "10.0.0.5", "dev.corp.example": "10.0.0.5"},
		cnames: map[string]string{"dev.corp.example": "10-0-0-5.nip.io."},
	}
	orig := hostResolver
	hostResolver = fake
	t.Cleanup(func() { hostResolver = orig })
	ws := &workspace.Resolved{
		Name:          "w",
		AllowedHosts:  []string{"10-0-0-5.nip.io", "dev.corp.example", "10.9.9.9"},
		InternalZones: []string{"dev.corp.example"},
	}
	data, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	var got struct {
		Allow         []vmRule `json:"allow"`
		InternalZones []string `json:"internal_zones"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	var cidrs []string
	for _, r := range got.Allow {
		cidrs = append(cidrs, r.CIDRs...)
	}
	if !slices.Equal(cidrs, []string{"10.9.9.9/32"}) {
		t.Fatalf("allow CIDRs = %v, want only the explicit IP", cidrs)
	}
	if !slices.Equal(got.InternalZones, []string{"dev.corp.example"}) {
		t.Fatalf("internal_zones = %v, want [dev.corp.example]", got.InternalZones)
	}
}

func TestLegacyAliasWarnings(t *testing.T) {
	t.Parallel()
	r := &fakeResolver{
		ips: map[string]string{
			"db.corp.example":      "10.0.0.5",
			"wiki.corp.example":    "10.0.0.6",
			"git.corp.example":     "10.0.0.7",
			"cdn.example.com":      "93.184.216.34",
			"plain.corp.example":   "10.0.0.8",
			"api.lab.corp.example": "10.0.0.9",
		},
		cnames: map[string]string{
			"db.corp.example":      "db-node.corp.example.",
			"wiki.corp.example":    "wiki.other.example.",
			"git.corp.example":     "git.internal.example.",
			"cdn.example.com":      "edge.cdn.example.net.",
			"api.lab.corp.example": "api.lab.corp.example.",
		},
	}
	hosts := []string{"db.corp.example", "wiki.corp.example", "git.corp.example", "cdn.example.com", "plain.corp.example", "api.lab.corp.example", "10.1.2.3", "*.wild.example", "missing.corp.example"}
	got := legacyAliasWarnings(context.Background(), r, hosts, []string{"internal.example"})
	if len(got) != 2 || !strings.Contains(got[0], `"db.corp.example" is an alias of "db-node.corp.example"`) || !strings.Contains(got[1], `"wiki.corp.example" is an alias of "wiki.other.example"`) {
		t.Fatalf("warnings = %q, want db.corp.example and wiki.corp.example", got)
	}
	if got := legacyAliasWarnings(context.Background(), r, hosts, []string{"corp.example", "other.example", "internal.example"}); len(got) != 0 {
		t.Fatalf("warnings with the zones trusted = %q, want none", got)
	}
}

func TestVMPolicyIPv6(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		data, err := vmPolicy(context.Background(), &workspace.Resolved{Name: "w", IPv6: enabled})
		if err != nil {
			t.Fatalf("vmPolicy: %v", err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("unmarshal %s: %v", data, err)
		}
		v, ok := got["ipv6"]
		// Leaving the key out when IPv6 is off keeps the policy readable by brokers that predate it.
		if enabled != ok || (ok && string(v) != "true") {
			t.Fatalf("ipv6=%v: policy = %s", enabled, data)
		}
	}
}

func TestVMSharesLimit(t *testing.T) {
	t.Parallel()
	oc, _ := agent.Lookup("opencode1")
	for _, tc := range []struct{ docker, diskTmp bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		// The default workspace has a state disk and a cache disk.
		limit := vm.MaxShares(tc.docker, tc.diskTmp, true, true)
		root := t.TempDir()
		paths := make([]string, limit+1)
		for i := range paths {
			paths[i] = filepath.Join(root, fmt.Sprintf("p%02d", i))
			if err := os.Mkdir(paths[i], 0o750); err != nil {
				t.Fatal(err)
			}
		}
		ws := &workspace.Resolved{Name: "w", Paths: paths[:limit], Agent: oc, EnableDocker: tc.docker}
		if tc.diskTmp {
			ws.TmpStorage = config.TmpStorageDisk
		}
		if _, err := vmShares(ws); err != nil {
			t.Fatalf("%+v: %d shares: %v", tc, limit, err)
		}
		ws.Paths = paths
		_, err := vmShares(ws)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceed the limit of %d", limit)) {
			t.Fatalf("%+v: %d shares: err = %v, want limit error", tc, limit+1, err)
		}
	}
}

func TestVMReloadSharesLimit(t *testing.T) {
	t.Parallel()
	oc, _ := agent.Lookup("opencode1")
	// A VM booted without state and cache disks has room for more shares than
	// a fresh boot of the same workspace, which attaches both.
	boot := vm.MaxShares(false, false, true, true)
	running := vm.Spec{}
	limit := vm.SpecMaxShares(running)
	if limit <= boot {
		t.Fatalf("running limit %d, boot limit %d: want room for more shares without the disks", limit, boot)
	}
	root := t.TempDir()
	paths := make([]string, limit+1)
	for i := range paths {
		paths[i] = filepath.Join(root, fmt.Sprintf("p%02d", i))
		if err := os.Mkdir(paths[i], 0o750); err != nil {
			t.Fatal(err)
		}
	}
	ws := &workspace.Resolved{Name: "w", Paths: paths[:limit], Agent: oc}
	if _, err := vmShares(ws); err == nil {
		t.Fatalf("boot with %d shares: want the limit error", limit)
	}
	if _, err := vmReloadShares(ws, running); err != nil {
		t.Fatalf("reload with %d shares: %v", limit, err)
	}
	ws.Paths = paths
	if _, err := vmReloadShares(ws, running); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceed the limit of %d", limit)) {
		t.Fatalf("reload with %d shares: err = %v, want limit error", limit+1, err)
	}
}

func TestVMSharesPaths(t *testing.T) {
	t.Parallel()
	oc, _ := agent.Lookup("opencode1")
	tests := []struct {
		name    string
		setup   func(t *testing.T, root string) string
		wantErr string
		missing bool
	}{
		{
			name: "existing directory",
			setup: func(t *testing.T, root string) string {
				p := filepath.Join(root, "project")
				if err := os.Mkdir(p, 0o750); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name: "symlink to directory",
			setup: func(t *testing.T, root string) string {
				target := filepath.Join(root, "target")
				if err := os.Mkdir(target, 0o750); err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(root, "link")
				if err := os.Symlink(target, p); err != nil {
					t.Fatal(err)
				}
				return p
			},
		},
		{
			name:    "missing path",
			setup:   func(_ *testing.T, root string) string { return filepath.Join(root, "missing") },
			missing: true,
		},
		{
			name: "regular file",
			setup: func(t *testing.T, root string) string {
				p := filepath.Join(root, "file.txt")
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			},
			wantErr: "is not a directory",
		},
		{
			name: "dangling symlink",
			setup: func(t *testing.T, root string) string {
				p := filepath.Join(root, "dangling")
				if err := os.Symlink(filepath.Join(root, "gone"), p); err != nil {
					t.Fatal(err)
				}
				return p
			},
			missing: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := tt.setup(t, t.TempDir())
			ws := &workspace.Resolved{Name: "w", Paths: []string{p}, Agent: oc}
			shares, err := vmShares(ws)
			if tt.wantErr == "" && !tt.missing {
				if err != nil {
					t.Fatalf("vmShares: %v", err)
				}
				want := []vm.Share{{HostPath: p, GuestPath: p}}
				if !slices.Equal(shares, want) {
					t.Fatalf("shares = %+v, want %+v", shares, want)
				}
				return
			}
			if err == nil {
				t.Fatalf("vmShares accepted %q: %+v", p, shares)
			}
			for _, part := range []string{`workspace "w"`, fmt.Sprintf("path %q", p)} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("err = %v, want it to contain %s", err, part)
				}
			}
			if tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantErr)
			}
			if tt.missing {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("err = %v, want os.ErrNotExist", err)
				}
				if _, statErr := os.Stat(p); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("missing path created: %v", statErr)
				}
			}
		})
	}
}

func TestVMShares(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := filepath.Join(home, "project")
	tools := filepath.Join(home, "tools")
	file := filepath.Join(home, "file.txt")
	for _, d := range []string{project, tools} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	oc, _ := agent.Lookup("opencode1")
	guestOpenCodeDir, guestOpenCodeState := oc.State[0].Path, oc.State[1].Path
	cacheDir := filepath.Join(home, ".cache", "jailoc", "w")
	ws := &workspace.Resolved{
		Name:  "w",
		Paths: []string{project},
		Agent: oc,
		Mounts: []string{
			tools + ":/opt/tools:ro",
			project + ":" + project + ":ro",
			"~/created:/opt/created",
			"~/data:" + guestOpenCodeDir,
		},
	}
	shares, err := vmShares(ws)
	if err != nil {
		t.Fatalf("vmShares: %v", err)
	}
	want := []vm.Share{
		{HostPath: filepath.Join(home, "data"), GuestPath: guestOpenCodeDir},
		{HostPath: filepath.Join(home, "created"), GuestPath: "/opt/created"},
		{HostPath: tools, GuestPath: "/opt/tools", ReadOnly: true},
		{HostPath: project, GuestPath: project},
	}
	slices.SortFunc(want, func(a, b vm.Share) int { return strings.Compare(a.GuestPath, b.GuestPath) })
	if !slices.Equal(shares, want) {
		t.Fatalf("shares =\n%+v\nwant\n%+v", shares, want)
	}
	if info, err := os.Stat(filepath.Join(home, "created")); err != nil || !info.IsDir() {
		t.Fatalf("mount source not created: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(cacheDir, "tui-plugin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "tui-container.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	binds, err := vmGuestData(ws, cacheDir, shares, true)
	if err != nil {
		t.Fatalf("vmGuestData: %v", err)
	}
	wantBinds := []guest.Bind{
		{Source: guest.ReadOnlyHostDir + "/config", Target: guestConfigDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache", Target: guestCacheDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache/tui-plugin", Target: tuiPluginContainerDir, ReadOnly: true},
		{Source: guest.StateDiskDir + "/opencode-state", Target: guestOpenCodeState},
		{Source: guest.StateDiskDir + "/opencode1-omo", Target: "/home/agent/.omo"},
		{Source: guest.CacheDiskDir + "/cache", Target: guestUserCache},
	}
	if !slices.Equal(binds, wantBinds) {
		t.Fatalf("binds =\n%+v\nwant\n%+v", binds, wantBinds)
	}
	data := vm.GuestDataDir(vmStateDir("w"))
	if b, err := os.ReadFile(filepath.Join(vm.GuestReadOnlyDir(vmStateDir("w")), "cache", "tui-container.json")); err != nil || string(b) != "{}" { //nolint:gosec // G304: test file
		t.Fatalf("cache not copied: %q %v", b, err)
	}
	for _, b := range binds {
		if b.Target == guestOpenCodeDir {
			t.Fatalf("opencode-data bound although a mount covers it: %+v", b)
		}
	}

	ws.Agent, _ = agent.Lookup("claude")
	binds, err = vmGuestData(ws, cacheDir, shares, true)
	if err != nil {
		t.Fatalf("vmGuestData: %v", err)
	}
	wantBinds = []guest.Bind{
		{Source: guest.ReadOnlyHostDir + "/config", Target: guestConfigDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache", Target: guestCacheDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache/tui-plugin", Target: tuiPluginContainerDir, ReadOnly: true},
		{Source: guest.StateDiskDir + "/claude", Target: "/home/agent/.claude"},
		{Source: guest.CacheDiskDir + "/cache", Target: guestUserCache},
	}
	if !slices.Equal(binds, wantBinds) {
		t.Fatalf("claude binds =\n%+v\nwant\n%+v", binds, wantBinds)
	}
	// The guest prepares the state directories on the disks; the host
	// creates nothing for them.
	if _, err := os.Stat(filepath.Join(data, "home")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("home directory created in the guest data directory: %v", err)
	}

	// Every harness keeps its state directories on the state disk.
	for _, name := range []string{"copilot", "agy", "vibe"} {
		ws.Agent, _ = agent.Lookup(name)
		binds, err = vmGuestData(ws, cacheDir, shares, true)
		if err != nil {
			t.Fatalf("vmGuestData %s: %v", name, err)
		}
		for _, d := range ws.Agent.State {
			want := guest.Bind{Source: guest.StateDiskDir + "/" + d.Name, Target: d.Path}
			if !slices.Contains(binds, want) {
				t.Fatalf("%s binds %+v lack %+v", name, binds, want)
			}
		}
		if want := (guest.Bind{Source: guest.CacheDiskDir + "/cache", Target: guestUserCache}); !slices.Contains(binds, want) {
			t.Fatalf("%s binds %+v lack %+v", name, binds, want)
		}
	}

	ws.Mounts = []string{file + ":/opt/file.txt:ro"}
	if _, err := vmShares(ws); err == nil {
		t.Fatal("vmShares accepted a file mount")
	}

	// A missing read-only source would share an empty directory.
	missing := filepath.Join(home, "missing")
	ws.Mounts = []string{missing + ":/opt/missing:ro"}
	if _, err := vmShares(ws); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("vmShares with a missing read-only source: err = %v, want does not exist", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing read-only source created: %v", err)
	}
	// The built-in ~/.agents mount is read-only, but its missing source is
	// still created so a host without ~/.agents boots.
	ws.Mounts = []string{filepath.Join(home, ".agents") + ":/home/agent/.agents:ro"}
	if _, err := vmShares(ws); err != nil {
		t.Fatalf("vmShares with a missing default mount source: %v", err)
	}
	if info, err := os.Stat(filepath.Join(home, ".agents")); err != nil || !info.IsDir() {
		t.Fatalf("default mount source not created: %v", err)
	}
}

func TestVMAgentProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	oc, _ := agent.Lookup("opencode1")
	dataDir, stateDir := oc.State[0].Path, oc.State[1].Path
	cacheDir := filepath.Join(home, ".cache", "jailoc", "w")
	profile := config.NamedProfile("work")
	ws := &workspace.Resolved{
		Name:         "w",
		Agent:        oc,
		AgentProfile: &profile,
		Mounts:       []string{"~/data:" + dataDir},
	}

	shares, err := vmShares(ws)
	if err != nil {
		t.Fatalf("vmShares: %v", err)
	}
	profileDir := filepath.Join(home, ".local", "share", "jailoc", "profiles", "work")
	want := []vm.Share{
		{HostPath: filepath.Join(home, "data"), GuestPath: dataDir},
		{HostPath: filepath.Join(profileDir, "opencode-state"), GuestPath: stateDir},
		{HostPath: filepath.Join(profileDir, "opencode1-omo"), GuestPath: oc.State[2].Path},
	}
	if !slices.Equal(shares, want) {
		t.Fatalf("shares =\n%+v\nwant\n%+v", shares, want)
	}
	binds, err := vmGuestData(ws, cacheDir, shares, true)
	if err != nil {
		t.Fatalf("vmGuestData: %v", err)
	}
	wantBinds := []guest.Bind{
		{Source: guest.ReadOnlyHostDir + "/config", Target: guestConfigDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache", Target: guestCacheDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache/tui-plugin", Target: tuiPluginContainerDir, ReadOnly: true},
		{Source: guest.CacheDiskDir + "/cache", Target: guestUserCache},
	}
	if !slices.Equal(binds, wantBinds) {
		t.Fatalf("named profile binds =\n%+v\nwant\n%+v", binds, wantBinds)
	}

	// Claude Code's defaults go into the profile on start only: on reload
	// the agent may be writing the file.
	ws.Agent, _ = agent.Lookup("claude")
	claudeJSON := filepath.Join(profileDir, "claude", ".claude.json")
	if shares, err = vmShares(ws); err != nil {
		t.Fatalf("vmShares: %v", err)
	}
	if _, err := vmGuestData(ws, cacheDir, shares, false); err != nil {
		t.Fatalf("vmGuestData reload: %v", err)
	}
	if _, err := os.Stat(claudeJSON); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reload wrote %s: %v", claudeJSON, err)
	}
	if _, err := vmGuestData(ws, cacheDir, shares, true); err != nil {
		t.Fatalf("vmGuestData: %v", err)
	}
	if b, err := os.ReadFile(claudeJSON); err != nil || !strings.Contains(string(b), `"bypassPermissionsModeAccepted": true`) { //nolint:gosec // G304: test file
		t.Fatalf("claude profile global config = %q, %v", b, err)
	}
	ws.Agent = oc

	ephemeral := config.EphemeralProfile()
	ws.AgentProfile = &ephemeral
	ws.Mounts = nil
	if shares, err = vmShares(ws); err != nil || len(shares) != 0 {
		t.Fatalf("ephemeral profile shares = %+v, %v", shares, err)
	}
	if binds, err = vmGuestData(ws, cacheDir, nil, true); err != nil {
		t.Fatalf("vmGuestData: %v", err)
	}
	wantBinds = []guest.Bind{
		{Source: guest.ReadOnlyHostDir + "/config", Target: guestConfigDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache", Target: guestCacheDir, ReadOnly: true},
		{Source: guest.ReadOnlyHostDir + "/cache/tui-plugin", Target: tuiPluginContainerDir, ReadOnly: true},
		{Source: guest.StateDiskDir + "/ephemeral/opencode-data", Target: dataDir},
		{Source: guest.StateDiskDir + "/ephemeral/opencode-state", Target: stateDir},
		{Source: guest.StateDiskDir + "/ephemeral/opencode1-omo", Target: oc.State[2].Path},
		{Source: guest.CacheDiskDir + "/cache", Target: guestUserCache},
	}
	if !slices.Equal(binds, wantBinds) {
		t.Fatalf("ephemeral binds =\n%+v\nwant\n%+v", binds, wantBinds)
	}
	// An older layout kept the ephemeral state in the guest data directory.
	leftover := filepath.Join(vm.GuestDataDir(vmStateDir("w")), "ephemeral", "opencode-data", "session.json")
	if err := os.MkdirAll(filepath.Dir(leftover), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leftover, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := vmGuestData(ws, cacheDir, nil, false); err != nil {
		t.Fatalf("vmGuestData reload: %v", err)
	}
	if _, err := os.Stat(leftover); err != nil {
		t.Fatalf("reload emptied ephemeral state: %v", err)
	}
	if _, err := vmGuestData(ws, cacheDir, nil, true); err != nil {
		t.Fatalf("vmGuestData start: %v", err)
	}
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("start kept ephemeral state: %v", err)
	}
}

func TestClaimProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profile := config.NamedProfile("work")
	ws := func(name string) *workspace.Resolved {
		return &workspace.Resolved{Name: name, AgentProfile: &profile}
	}
	lock := filepath.Join(profilesDir(), "work", "lock")

	if err := claimProfile(ws("a")); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if b, _ := os.ReadFile(lock); string(b) != "a\n" { //nolint:gosec // G304: test file
		t.Fatalf("lock = %q, want a", b)
	}
	// The VM of a does not run: its claim is stale.
	if err := claimProfile(ws("b")); err != nil {
		t.Fatalf("take over stale claim: %v", err)
	}
	if err := releaseProfile("a", "work"); err != nil {
		t.Fatalf("release by non-owner: %v", err)
	}
	if b, _ := os.ReadFile(lock); string(b) != "b\n" { //nolint:gosec // G304: test file
		t.Fatalf("lock after foreign release = %q, want b", b)
	}
	if err := releaseProfile("b", "work"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if b, _ := os.ReadFile(lock); len(b) != 0 { //nolint:gosec // G304: test file
		t.Fatalf("lock after release = %q", b)
	}

	// A running VM of b with the profile holds it.
	state := vmStateDir("b")
	if err := vm.WriteSpec(vm.Spec{StateDir: state, Workspace: "b", Profile: "work"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(state), fmt.Appendf(nil, `{"pid":%d,"ready":true}`, os.Getpid()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := claimProfile(ws("b")); err != nil {
		t.Fatalf("claim b: %v", err)
	}
	err := claimProfile(ws("a"))
	assertContains(t, fmt.Sprint(err), `profile "work" is in use by running workspace "b"`)
}

func TestCheckNestedShares(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	outside := filepath.Join(dir, "outside")
	for _, d := range []string{filepath.Join(project, "real"), outside} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(project, "link")); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}
	// A path that leaves through an alias and comes back through a link
	// inside the read-write share.
	external := filepath.Join(dir, "external")
	if err := os.Symlink(filepath.Join(alias, "link"), external); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		shares  []vm.Share
		wantErr string
	}{
		{"link reached through an alias", []vm.Share{{HostPath: project}, {HostPath: filepath.Join(alias, "link", "child"), GuestPath: "/data"}}, "symbolic link"},
		{"link reached through an outside link", []vm.Share{{HostPath: project}, {HostPath: filepath.Join(external, "child"), GuestPath: "/data"}}, "symbolic link"},
		{"alias of the read-write share itself", []vm.Share{{HostPath: project}, {HostPath: alias, GuestPath: "/data"}}, ""},
		{"nested directory", []vm.Share{{HostPath: project}, {HostPath: filepath.Join(project, "real"), GuestPath: "/data"}}, ""},
		{"separate directories", []vm.Share{{HostPath: project}, {HostPath: outside, GuestPath: "/data"}}, ""},
		{"link in read-only share", []vm.Share{{HostPath: project, ReadOnly: true}, {HostPath: filepath.Join(project, "link"), GuestPath: "/data"}}, ""},
		{"link in read-write share", []vm.Share{{HostPath: project}, {HostPath: filepath.Join(project, "link", "x"), GuestPath: "/data"}}, "symbolic link"},
		{"link below an alias of a read-write share", []vm.Share{{HostPath: alias}, {HostPath: filepath.Join(project, "link"), GuestPath: "/data"}}, "symbolic link"},
		{"directory below an alias of a read-write share", []vm.Share{{HostPath: alias}, {HostPath: filepath.Join(project, "real"), GuestPath: "/data"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkNestedShares(tt.shares)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkNestedShares() = nil, want %q", tt.wantErr)
			}
			assertContains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestDanglingShareLinks(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	dotfiles := filepath.Join(home, "dotfiles")
	project := filepath.Join(home, "project")
	for _, d := range []string{dotfiles, filepath.Join(project, "sub")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	instructions := filepath.Join(dotfiles, "AGENTS.md")
	if err := os.WriteFile(instructions, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		filepath.Join(project, "AGENTS.md"): instructions,
		filepath.Join(project, "local"):     "sub",
		filepath.Join(project, "system"):    "/bin",
		filepath.Join(project, "broken"):    filepath.Join(home, "missing"),
		filepath.Join(dotfiles, "relative"): "AGENTS.md",
		filepath.Join(dotfiles, "absolute"): instructions,
	}
	for link, target := range links {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	projectShare := vm.Share{HostPath: project, GuestPath: project}
	dotfilesAtHostPath := vm.Share{HostPath: dotfiles, GuestPath: dotfiles, ReadOnly: true}
	dotfilesRemapped := vm.Share{HostPath: dotfiles, GuestPath: "/home/agent/.dotfiles", ReadOnly: true}
	tests := []struct {
		name      string
		shares    []vm.Share
		snapshots []string
		want      []string
	}{
		{"target not shared", []vm.Share{projectShare}, nil, []string{filepath.Join(project, "AGENTS.md")}},
		{"target shared at its host path", []vm.Share{projectShare, dotfilesAtHostPath}, nil, nil},
		{"target snapshotted at its host path", []vm.Share{projectShare}, []string{instructions}, nil},
		{"absolute link in a remapped mount", []vm.Share{dotfilesRemapped}, nil, []string{filepath.Join(dotfiles, "absolute")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			covered := slices.Clone(tt.snapshots)
			for _, s := range tt.shares {
				covered = append(covered, s.GuestPath)
			}
			var got []string
			for _, l := range danglingShareLinks(tt.shares, covered, home) {
				got = append(got, l.link)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("danglingShareLinks() links = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDanglingLinkWarningEscapesPaths(t *testing.T) {
	t.Parallel()
	got := danglingLinkWarning("ws", shareLink{
		link:   "/p/evil\x1b]0;title\x07",
		target: "/home/u/\x1b[2Jx",
		guest:  "/home/u/\x1b[2Jx",
	})
	if strings.ContainsAny(got, "\x1b\x07") {
		t.Fatalf("danglingLinkWarning() = %q, contains raw control characters", got)
	}
	assertContains(t, got, `"/p/evil\x1b]0;title\a"`)
}

func TestDanglingLinkWarningFix(t *testing.T) {
	t.Parallel()
	file := danglingLinkWarning("ws", shareLink{link: "/p/AGENTS.md", target: "/h/dotfiles/AGENTS.md", guest: "/h/dotfiles/AGENTS.md"})
	assertContains(t, file, `snapshot its target at "/h/dotfiles/AGENTS.md", or mount the directory that contains it at "/h/dotfiles"`)
	dir := danglingLinkWarning("ws", shareLink{link: "/p/skills", target: "/h/dotfiles/skills", guest: "/h/dotfiles/skills", dir: true})
	assertContains(t, dir, `mount or snapshot its target at "/h/dotfiles/skills"`)
}

func TestReadRegular(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.json"), make([]byte, 11), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.json")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if data, err := readRegular(root, "ok.json", 10); err != nil || string(data) != "{}" {
		t.Fatalf("readRegular(ok.json) = %q, %v", data, err)
	}
	for name, want := range map[string]string{"big.json": "larger than", "fifo.json": "not a regular file", "link.json": "escapes"} {
		_, err := readRegular(root, name, 10)
		if err == nil {
			t.Fatalf("readRegular(%s) = nil error", name)
		}
		assertContains(t, err.Error(), want)
	}
}

func TestVMPolicyHTTPRules(t *testing.T) {
	// t.Setenv is incompatible with t.Parallel: HOME decides where the
	// inspection CA is stored.
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := &workspace.Resolved{
		Name: "w",
		NetworkRules: []config.NetworkRule{
			{Name: "plain", Allow: []string{"example.com"}},
			{Name: "gh", Allow: []string{"api.github.com"}, HTTP: &config.HTTPMatch{Methods: []string{"get", "Head", "GET"}, Paths: []string{"/repos/seznam/*", "/repos/seznam/*"}}},
			{Name: "any-method", Allow: []string{"*.example.org"}, HTTP: &config.HTTPMatch{Methods: []string{"get", "*"}}},
			{Name: "no-delete", Deny: []string{"10.0.0.0/8"}, Proto: "tcp", Ports: []config.RulePort{"8080"}, HTTP: &config.HTTPMatch{Methods: []string{"delete"}}},
			{Name: "empty", Allow: []string{"empty.example"}, HTTP: &config.HTTPMatch{}},
		},
	}
	data, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	var got struct {
		Deny    []vmRule   `json:"deny"`
		Allow   []vmRule   `json:"allow"`
		Inspect *vmInspect `json:"inspect"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	if len(got.Allow) != 4 || len(got.Deny) != 1 {
		t.Fatalf("policy = %s", data)
	}
	if got.Allow[0].HTTP != nil {
		t.Fatalf("plain rule has http: %+v", got.Allow[0])
	}
	gh := got.Allow[1].HTTP
	if gh == nil || !slices.Equal(gh.Methods, []string{"GET", "HEAD"}) || !slices.Equal(gh.Paths, []string{"/repos/seznam/*"}) {
		t.Fatalf("gh http = %+v", gh)
	}
	if h := got.Allow[2].HTTP; h == nil || !slices.Equal(h.Methods, []string{"*"}) || len(h.Paths) != 0 {
		t.Fatalf("any-method http = %+v", h)
	}
	if h := got.Deny[0].HTTP; h == nil || !slices.Equal(h.Methods, []string{"DELETE"}) || got.Deny[0].Proto != "tcp" || !slices.Equal(got.Deny[0].CIDRs, []string{"10.0.0.0/8"}) {
		t.Fatalf("deny rule = %+v", got.Deny[0])
	}
	// An empty http table must survive as an object: it means inspect everything.
	assertContains(t, string(data), `"name":"empty","names":["empty.example"],"proto":"tcp","http":{}`)
	assertContains(t, string(data), `"name":"gh","names":["api.github.com"],"proto":"tcp","http":{"methods":["GET","HEAD"],"paths":["/repos/seznam/*"]}`)

	stateDir := filepath.Join(home, ".cache", "jailoc-vm", "workspaces", "w")
	want := &vmInspect{CACert: filepath.Join(stateDir, "inspect-ca.pem"), CAKey: filepath.Join(stateDir, "inspect-ca.key")}
	if got.Inspect == nil || *got.Inspect != *want {
		t.Fatalf("inspect = %+v, want %+v", got.Inspect, want)
	}
	if _, err := os.Stat(got.Inspect.CACert); err != nil {
		t.Fatalf("CA certificate not created: %v", err)
	}
	if strings.Contains(string(data), "BEGIN") {
		t.Fatalf("policy embeds key material: %s", data)
	}
}

func TestVMBuilderPolicyHTTPRules(t *testing.T) {
	// t.Setenv is incompatible with t.Parallel: HOME decides where the
	// inspection CA would be stored. Stderr is swapped to read the warning.
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := &workspace.Resolved{
		Name: "w",
		NetworkRules: []config.NetworkRule{
			{Name: "plain", Allow: []string{"example.com"}},
			{Name: "gh", Allow: []string{"api.github.com"}, Ports: []config.RulePort{"443"}, HTTP: &config.HTTPMatch{Methods: []string{"get"}, Paths: []string{"/repos/*"}}},
			{Name: "no-delete", Deny: []string{"10.0.0.0/8"}, HTTP: &config.HTTPMatch{Methods: []string{"delete"}}},
			{Name: "no", Deny: []string{"bad.example"}},
		},
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	data, err := vmBuilderPolicy(context.Background(), ws)
	os.Stderr = stderr
	_ = w.Close()
	warning, _ := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("vmBuilderPolicy: %v", err)
	}

	const want = `{"deny":[{"name":"no","names":["bad.example"],"proto":"tcp"}],"allow":[{"name":"plain","names":["example.com"],"proto":"tcp"},{"name":"gh","names":["api.github.com"],"proto":"tcp","ports":["443"]}]}`
	if string(data) != want {
		t.Fatalf("builder policy = %s\nwant %s", data, want)
	}
	for _, unwanted := range []string{`"http"`, `"inspect"`, "no-delete"} {
		if strings.Contains(string(data), unwanted) {
			t.Fatalf("builder policy contains %s: %s", unwanted, data)
		}
	}
	assertContains(t, string(warning), "WARNING: the isolated image build does not inspect HTTPS")
	if _, err := os.Stat(filepath.Join(home, ".cache", "jailoc-vm", "workspaces", "w", "inspect-ca.pem")); !os.IsNotExist(err) {
		t.Fatalf("builder policy created the inspection CA: %v", err)
	}

	// The workspace's own policy is unchanged.
	full, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	assertContains(t, string(full), `"http":{"methods":["GET"],"paths":["/repos/*"]}`)
	assertContains(t, string(full), `"inspect"`)
}

func TestVMBuilderPolicyWithoutHTTPRulesIsUnchanged(t *testing.T) {
	// No HTTP rules: same policy as the workspace's, and no warning.
	ws := &workspace.Resolved{
		Name:         "no-http-builder-test",
		NetworkRules: []config.NetworkRule{{Name: "dev", Allow: []string{"github.com"}}, {Name: "no", Deny: []string{"bad.example"}}},
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	builder, err := vmBuilderPolicy(context.Background(), ws)
	os.Stderr = stderr
	_ = w.Close()
	warning, _ := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("vmBuilderPolicy: %v", err)
	}
	full, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	if string(builder) != string(full) {
		t.Fatalf("builder policy = %s, want %s", builder, full)
	}
	if len(warning) != 0 {
		t.Fatalf("warning = %q, want none", warning)
	}
}

func TestVMPolicyHTTPUpstreamCA(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	rules := []config.NetworkRule{{Name: "gh", Allow: []string{"api.github.com"}, HTTP: &config.HTTPMatch{}}}
	tests := []struct {
		name   string
		bundle config.CABundle
		want   string
	}{
		{"automatic", config.AutomaticCABundle(), ""},
		{"disabled", config.DisabledCABundle(), ""},
		{"custom absolute", config.CustomCABundle("/etc/corp/ca.pem"), "/etc/corp/ca.pem"},
		{"custom tilde", config.CustomCABundle("~/corp/ca.pem"), filepath.Join(home, "corp", "ca.pem")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := vmPolicy(context.Background(), &workspace.Resolved{Name: "w", NetworkRules: rules, CABundle: tc.bundle})
			if err != nil {
				t.Fatalf("vmPolicy: %v", err)
			}
			var got struct {
				Inspect *vmInspect `json:"inspect"`
			}
			if err := json.Unmarshal(data, &got); err != nil || got.Inspect == nil {
				t.Fatalf("policy = %s, err = %v", data, err)
			}
			if got.Inspect.UpstreamCA != tc.want {
				t.Fatalf("upstream_ca = %q, want %q", got.Inspect.UpstreamCA, tc.want)
			}
			if tc.want == "" && strings.Contains(string(data), "upstream_ca") {
				t.Fatalf("empty upstream_ca is serialized: %s", data)
			}
		})
	}
}

func TestVMPolicyWithoutHTTPRulesIsUnchanged(t *testing.T) {
	// No HOME override: without http rules no CA may be created at all.
	ws := &workspace.Resolved{
		Name:         "no-http-policy-test",
		NetworkRules: []config.NetworkRule{{Name: "dev", Allow: []string{"github.com"}}, {Name: "no", Deny: []string{"bad.example"}}},
		CABundle:     config.CustomCABundle("/etc/corp/ca.pem"),
	}
	data, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	const want = `{"deny":[{"name":"no","names":["bad.example"],"proto":"tcp"}],"allow":[{"name":"dev","names":["github.com"],"proto":"tcp"}]}`
	if string(data) != want {
		t.Fatalf("policy = %s, want %s", data, want)
	}
}

func TestCompileVMRuleRejectsInvalidHTTP(t *testing.T) {
	t.Parallel()
	for _, h := range []*config.HTTPMatch{
		{Methods: []string{"GET POST"}},
		{Methods: []string{""}},
		{Paths: []string{"repos"}},
		{Paths: []string{"/a/**/b"}},
	} {
		if _, err := compileVMRule("r", "tcp", nil, []string{"example.com"}, h); err == nil {
			t.Errorf("compileVMRule(%+v) error = nil", h)
		}
	}
}

func TestVMPolicyQuiet(t *testing.T) {
	t.Parallel()
	off, on := false, true
	ws := &workspace.Resolved{
		Name: "w",
		NetworkRules: []config.NetworkRule{
			{Name: "quiet-allow", Allow: []string{"registry.example.com"}, Log: &off},
			{Name: "explicit-log", Allow: []string{"a.example.com"}, Log: &on},
			{Name: "default-log", Allow: []string{"b.example.com"}},
			{Name: "quiet-deny", Deny: []string{"telemetry.example.com"}, Log: &off},
		},
	}
	for name, build := range map[string]func(context.Context, *workspace.Resolved) ([]byte, error){"policy": vmPolicy, "builder": vmBuilderPolicy} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data, err := build(context.Background(), ws)
			if err != nil {
				t.Fatalf("build policy: %v", err)
			}
			if n := strings.Count(string(data), `"quiet"`); n != 2 {
				t.Fatalf("policy has %d quiet fields, want 2: %s", n, data)
			}
			assertContains(t, string(data), `"name":"quiet-allow","names":["registry.example.com"],"proto":"tcp","quiet":true`)
			assertContains(t, string(data), `"name":"quiet-deny","names":["telemetry.example.com"],"proto":"tcp","quiet":true`)
			assertContains(t, string(data), `"name":"explicit-log","names":["a.example.com"],"proto":"tcp"}`)
			assertContains(t, string(data), `"name":"default-log","names":["b.example.com"],"proto":"tcp"}`)
			p, err := netbroker.ParsePolicy(data, "test")
			if err != nil {
				t.Fatalf("broker rejects the policy: %v\n%s", err, data)
			}
			d := netbroker.Decide(p, netbroker.Env{
				Gateway: netip.MustParseAddr("192.168.127.1"),
				Subnet:  netip.MustParsePrefix("192.168.127.0/24"),
				Names:   []string{"registry.example.com"},
			}, netbroker.ProtoTCP, netip.MustParseAddrPort("93.184.216.34:443"))
			if !d.Allow || !d.Quiet {
				t.Fatalf("Decide = %+v, want allowed and quiet", d)
			}
		})
	}
}

func TestVMPolicyQuietHTTPRule(t *testing.T) {
	// t.Setenv is incompatible with t.Parallel: HOME decides where the
	// inspection CA is stored.
	t.Setenv("HOME", t.TempDir())
	off := false
	ws := &workspace.Resolved{
		Name: "w",
		NetworkRules: []config.NetworkRule{
			{Name: "web", Allow: []string{"*"}},
			{Name: "quiet-delete", Deny: []string{"example.com"}, HTTP: &config.HTTPMatch{Methods: []string{"delete"}}, Log: &off},
		},
	}
	data, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	assertContains(t, string(data), `"name":"quiet-delete","names":["example.com"],"proto":"tcp","http":{"methods":["DELETE"]},"quiet":true`)
	if _, err := netbroker.ParsePolicy(data, "test"); err != nil {
		t.Fatalf("broker rejects the policy: %v\n%s", err, data)
	}
}

func TestVMPolicyWithoutQuietRulesOmitsQuiet(t *testing.T) {
	t.Parallel()
	ws := &workspace.Resolved{Name: "w", NetworkRules: []config.NetworkRule{{Name: "r", Allow: []string{"example.com"}}}}
	data, err := vmPolicy(context.Background(), ws)
	if err != nil {
		t.Fatalf("vmPolicy: %v", err)
	}
	if strings.Contains(string(data), "quiet") {
		t.Fatalf("policy without log = false mentions quiet: %s", data)
	}
}

func TestVMFailure(t *testing.T) {
	t.Parallel()
	const enospc = "docker: failed to mkdir /var/lib/docker/tmp: no space left on device"
	console := "boot ok\n" +
		"time=... level=fatal msg=\"" + enospc + "\"\n" +
		"Filesystem      1K-blocks    Used Available Use% Mounted on\n" +
		"/dev/vda         20463184 20463184         0 100% /var/lib/docker\n" +
		"Filesystem      Inodes IUsed IFree IUse% Mounted on\n" +
		"/dev/vda        1310720 52311 1258409    4% /var/lib/docker\n" +
		"SECRET_TOKEN=hunter2\n"
	// The guest's init prints every df row behind the "jailoc-init:   " prefix.
	prefixedConsole := "jailoc-init: mounted\n" +
		"jailoc-init: data disk usage (after dockerd exit):\n" +
		"jailoc-init:   Filesystem           1K-blocks      Used Available Use% Mounted on\n" +
		"jailoc-init:   /dev/vdb             20463184  20463184         0 100% /var/lib/docker\n" +
		"jailoc-init:   Filesystem              Inodes      Used Available Use% Mounted on\n" +
		"jailoc-init:   /dev/vdb            1310720     52311   1258409   4% /var/lib/docker\n" +
		"jailoc-init: dockerd exited unexpectedly with status 1\n" +
		"level=fatal msg=\"" + enospc + "\"\n"
	initFailure := "jailoc-init: mounted\n" +
		"jailoc-init: data disk usage (after mount):\n" +
		"jailoc-init:   Filesystem           1K-blocks      Used Available Use% Mounted on\n" +
		"jailoc-init:   /dev/vdb             20463184   1000000  19000000   5% /var/lib/docker\n" +
		"resize2fs: Bad magic number in super-block\n" +
		"jailoc-init: resize2fs /dev/vdb failed\n"
	const dfBlocksHealthy = "Filesystem      1K-blocks    Used Available Use% Mounted on\n" +
		"/dev/vdb         20463184 20000000     12345  99% /var/lib/docker\n"
	const dfInodesHealthy = "Filesystem      Inodes IUsed IFree IUse% Mounted on\n" +
		"/dev/vdb        1310720 52311 1258409    4% /var/lib/docker\n"
	const dfInodesFull = "Filesystem      Inodes   IUsed IFree IUse% Mounted on\n" +
		"/dev/vdb        1310720 1310720     0  100% /var/lib/docker\n"
	const dfBlocksOK = "Filesystem      1K-blocks    Used Available Use% Mounted on\n" +
		"/dev/vdb         20463184  1000000  19000000   5% /var/lib/docker\n"
	const dfBlocksFull = "Filesystem      1K-blocks    Used Available Use% Mounted on\n" +
		"/dev/vdb         20463184 20463184         0 100% /var/lib/docker\n"
	hostAmbiguous := []string{"no guest console evidence", "root filesystem", "host's free space", "only if the console log shows"}
	notGuestFull := []string{"Docker data filesystem is full", "this is the guest filesystem, not the host"}
	tests := []struct {
		name       string
		stateError string
		spec       *vm.Spec
		console    *string
		supervisor string
		want       []string
		notWant    []string
		wantExact  string
	}{
		{
			name:       "shared builder ENOSPC in console",
			stateError: "docker not ready",
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", DiskSize: 20 << 30},
			console:    &console,
			want: []string{
				"docker not ready", "no space left on device", "console.log", "docker.img",
				"20 GiB", "[vm] builder_disk", "guest filesystem", "not the host", "df -k", "df -i",
				"/dev/vda         20463184 20463184         0 100% /var/lib/docker",
				"/dev/vda        1310720 52311 1258409    4% /var/lib/docker",
			},
			notWant: []string{"hunter2", "SECRET_TOKEN", "docker_disk"},
		},
		{
			name:       "isolated builder ENOSPC in state error",
			stateError: enospc,
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "proj-builder", DiskSize: 30 << 30},
			want:       []string{enospc, "30 GiB", `docker_disk of workspace "proj"`, "console.log (not found)"},
			notWant:    []string{"builder_disk"},
		},
		{
			name:       "workspace ENOSPC",
			stateError: enospc,
			spec:       &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj", DiskSize: 20 << 30},
			want:       []string{`docker_disk of workspace "proj"`},
		},
		{
			name:       "ENOSPC without spec",
			stateError: enospc,
			want:       []string{enospc, "docker.img", "builder_disk", "docker_disk"},
		},
		{
			name:       "ENOSPC from console without state error",
			supervisor: "irrelevant\n",
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder"},
			console:    &console,
			want:       []string{"no space left on device", "20 GiB", "builder_disk"},
		},
		{
			name:       "real init console format keeps prefixed df rows",
			stateError: "docker not ready",
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", DiskSize: 20 << 30},
			console:    &prefixedConsole,
			want: []string{
				"docker not ready", "inside the guest", "df -k", "df -i",
				"guest df: Filesystem           1K-blocks      Used Available Use% Mounted on",
				"guest df: /dev/vdb             20463184  20463184         0 100% /var/lib/docker",
				"guest df: Filesystem              Inodes      Used Available Use% Mounted on",
				"guest df: /dev/vdb            1310720     52311   1258409   4% /var/lib/docker",
				"guest: jailoc-init: dockerd exited unexpectedly with status 1",
				"[vm] builder_disk",
			},
			notWant: []string{"df -h", "jailoc-init:   ", "jailoc-init: mounted"},
		},
		{
			name:       "state-only ENOSPC may be the host and is not called guest full",
			stateError: "size data disk: " + enospc,
			spec:       &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj", DiskSize: 20 << 30},
			want: []string{
				"size data disk", "host", "console.log (not found)", "docker.img", "20 GiB",
				"no guest console evidence", `docker_disk of workspace "proj"`,
			},
			notWant: []string{"Docker data filesystem is full", "this is the guest filesystem, not the host"},
		},
		{
			name:       "state-only ENOSPC with unrelated console is not called guest full",
			stateError: "grow data disk: " + enospc,
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", DiskSize: 20 << 30},
			console:    new("boot ok\n"),
			want:       []string{"grow data disk", "host", "no guest console evidence", "[vm] builder_disk"},
			notWant:    []string{"Docker data filesystem is full", "console.log (not found)"},
		},
		{
			name:    "apk ENOSPC on the root path with a healthy docker df is not attributed to Docker",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj", DiskSize: 20 << 30},
			console: new("ERROR: unable to write /usr/lib/libfoo.so: No space left on device\n" + dfBlocksHealthy + dfInodesHealthy),
			want:    append([]string{"/usr/lib/libfoo.so", `docker_disk of workspace "proj"`}, hostAmbiguous...),
			notWant: notGuestFull,
		},
		{
			name:    "bare console ENOSPC without df or path is not attributed to Docker",
			spec:    &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder"},
			console: new("level=fatal msg=\"no space left on device\"\n"),
			want:    append([]string{"[vm] builder_disk"}, hostAmbiguous...),
			notWant: notGuestFull,
		},
		{
			name:    "inode exhaustion in the data df with a generic ENOSPC is guest evidence",
			spec:    &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder"},
			console: new("level=fatal msg=\"no space left on device\"\n" + dfBlocksOK + dfInodesFull),
			want:    []string{"Docker data filesystem is full", "this is the guest filesystem, not the host", "[vm] builder_disk"},
			notWant: []string{"no guest console evidence", "only if"},
		},
		{
			name:    "ENOSPC on a path under the data directory without df is guest evidence",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("level=fatal msg=\"docker: failed to mkdir /var/lib/docker/tmp: no space left on device\"\n"),
			want:    []string{"Docker data filesystem is full", `docker_disk of workspace "proj"`},
			notWant: []string{"no guest console evidence", "only if"},
		},
		{
			name:    "ENOSPC on exactly the data directory may be the root filesystem before the mount",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("mkdir /var/lib/docker: No space left on device\n"),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "ENOSPC on the data directory with a trailing slash is still exact",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("mkdir /var/lib/docker/: No space left on device\n"),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "ENOSPC on the data directory with a trailing dot is still exact",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("mkdir /var/lib/docker/.: No space left on device\n"),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "ENOSPC on the data directory is guest evidence when the latest df shows no free blocks",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("mkdir /var/lib/docker: No space left on device\n" + dfBlocksFull + dfInodesHealthy + dfBlocksFull),
			want:    []string{"Docker data filesystem is full"},
			notWant: []string{"no guest console evidence"},
		},
		{
			name: "a long path under the data directory keeps its guest evidence past the display cap",
			spec: &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("level=error msg=\"write /var/lib/docker/overlay2/" + strings.Repeat("a", 300) +
				"/diff/x: no space left on device\"\n"),
			want:    []string{"Docker data filesystem is full", "..."},
			notWant: append([]string{strings.Repeat("a", 250)}, "no guest console evidence"),
		},
		{
			name:    "an older full block df followed by a healthy one and a root path ENOSPC is ambiguous",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new(dfBlocksFull + dfBlocksOK + "ERROR: unable to write /usr/lib/libfoo.so: No space left on device\n"),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "an older full inode df followed by a healthy one and a root path ENOSPC is ambiguous",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new(dfInodesFull + dfInodesHealthy + "ERROR: unable to write /usr/lib/libfoo.so: No space left on device\n"),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "healthy blocks do not clear full inodes",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new(dfInodesFull + dfBlocksOK + "ERROR: unable to write /usr/lib/libfoo.so: No space left on device\n"),
			want:    []string{"Docker data filesystem is full"},
			notWant: []string{"no guest console evidence"},
		},
		{
			name:    "healthy inodes do not clear full blocks",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new(dfBlocksFull + dfInodesHealthy + "ERROR: unable to write /usr/lib/libfoo.so: No space left on device\n"),
			want:    []string{"Docker data filesystem is full"},
			notWant: []string{"no guest console evidence"},
		},
		{
			name:    "a path failure under the data directory is obsolete once a later df is healthy",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("docker: failed to mkdir /var/lib/docker/tmp: no space left on device\n" + dfBlocksOK + dfInodesHealthy),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "a path failure under the data directory after a healthy df is guest evidence",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new(dfBlocksOK + dfInodesHealthy + "docker: failed to mkdir /var/lib/docker/tmp: no space left on device\n"),
			want:    []string{"Docker data filesystem is full"},
			notWant: []string{"no guest console evidence"},
		},
		{
			name: "a zero-free row under an unknown df header is not guest evidence",
			spec: &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("fatal: no space left on device\n" +
				"Filesystem      Size  Used Avail Use% Mounted on\n" +
				"/dev/vdb         20G   20G     0 100% /var/lib/docker\n"),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "rounded 100 percent with free blocks is not exhaustion",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("fatal: no space left on device\n" + dfBlocksHealthy + dfInodesHealthy),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "a generic message that names the data directory but fails on another path is not attributed to Docker",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("level=error msg=\"cleanup of /var/lib/docker skipped; write /usr/lib/x: no space left on device\"\n" + dfBlocksOK + dfInodesHealthy),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:    "a sibling directory with the data directory as prefix is not the data directory",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "proj"},
			console: new("write /var/lib/docker-old/x: no space left on device\n"),
			want:    hostAmbiguous,
			notWant: notGuestFull,
		},
		{
			name:       "builder startup fatal shows the line and console path",
			stateError: "docker not ready",
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder"},
			console:    &initFailure,
			want:       []string{"docker not ready", "guest: jailoc-init: resize2fs /dev/vdb failed", "console.log"},
			notWant:    []string{"no space left", "Bad magic", "20463184", "Filesystem", "mounted", "builder_disk"},
		},
		{
			name:       "startup fatal without state error follows the supervisor summary",
			supervisor: "start: boom\n",
			console:    new("jailoc-init: mounting data disk failed\n"),
			want:       []string{"start: boom", "guest: jailoc-init: mounting data disk failed", "console.log"},
		},
		{
			name:       "startup fatal lines are bounded and capped",
			stateError: "docker not ready",
			console: func() *string {
				s := ""
				for i := range 10 {
					s += fmt.Sprintf("jailoc-init: step %d failed %s\n", i, strings.Repeat("z", 1000))
				}
				return &s
			}(),
			want:    []string{"docker not ready", "step 9 failed", "step 7 failed", "console.log"},
			notWant: []string{"step 6 failed", strings.Repeat("z", 400)},
		},
		{
			name:       "huge console only tail is read",
			stateError: "docker not ready",
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder"},
			console: func() *string {
				s := "no space left on device\n" + strings.Repeat("x", 64<<10) + "\n"
				return &s
			}(),
			wantExact: "docker not ready",
		},
		{
			name:       "fatal lines are capped",
			stateError: "no space left on device",
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder"},
			console: func() *string {
				s := "fatal: no space left on device " + strings.Repeat("y", 5000) + "\n"
				return &s
			}(),
			notWant: []string{strings.Repeat("y", 400)},
			want:    []string{"no space left on device"},
		},
		{
			name:       "state disk full while migrating the previous home",
			stateError: "guest did not become ready",
			spec:       &vm.Spec{Kind: vm.KindWorkspace, Workspace: "w", StateDisk: true, StateDiskSize: 10 << 30},
			console:    new("boot ok\njailoc-guest: state disk: migrate legacy home: copy opencode: write .migrating-opencode/db: no space left on device\n"),
			want: []string{
				"guest did not become ready", "guest: jailoc-guest: state disk: migrate legacy home",
				"agent state filesystem is full", "not the host's free space", "state.img", "10 GiB",
				`raise state_disk of workspace "w"`, "can only grow", "copied again at the next start",
			},
			notWant: []string{"docker.img", "docker_disk", "no guest console evidence", "root filesystem", "cache_disk"},
		},
		{
			name:    "cache disk full on a path on it",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "w", CacheDisk: true},
			console: new("level=ERROR msg=init error=\"open " + guest.CacheDiskDir + "/cache/x: no space left on device\"\n"),
			want:    []string{"~/.cache filesystem is full", "cache.img", "20 GiB", `raise cache_disk of workspace "w"`},
			notWant: []string{"docker.img", "docker_disk", "state_disk", "copied again", "no guest console evidence"},
		},
		{
			name:    "state disk full without a spec",
			console: new("jailoc-guest: state disk: state directory opencode: no space left on device\n"),
			want:    []string{"agent state filesystem is full", "state.img", "raise state_disk of the workspace"},
			notWant: []string{"docker_disk", "logical size", "copied again"},
		},
		{
			name:    "a full Docker disk takes precedence",
			spec:    &vm.Spec{Kind: vm.KindWorkspace, Workspace: "w", Docker: true, StateDisk: true},
			console: new("jailoc-guest: state disk: x: no space left on device\n" + enospc + "\n"),
			want:    []string{"Docker data filesystem is full", `raise docker_disk of workspace "w"`},
			notWant: []string{"agent state filesystem", "raise state_disk"},
		},
		{
			name:       "non-ENOSPC state error is unchanged",
			stateError: "libkrun failed",
			spec:       &vm.Spec{Kind: vm.KindBuilder, Workspace: "builder"},
			console:    new("level=fatal something else\n"),
			wantExact:  "libkrun failed",
		},
		{
			name:       "IRQ hint unchanged",
			supervisor: "start: IrqsExhausted\n",
			wantExact:  "the VM has more devices than libkrun can attach on this host (on x86_64 about 11 shared directories besides jailoc's own); remove some paths or mounts",
		},
		{
			name:       "last five supervisor lines",
			supervisor: "1\n2\n3\n4\n5\n6\n7\n",
			wantExact:  "3; 4; 5; 6; 7",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			logPath := filepath.Join(dir, "supervisor.log")
			if tt.supervisor != "" {
				if err := os.WriteFile(logPath, []byte(tt.supervisor), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.stateError != "" {
				data, err := json.Marshal(vm.State{PID: 1, Error: tt.stateError})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(vm.StateFile(dir), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.spec != nil {
				spec := *tt.spec
				spec.StateDir = dir
				if err := vm.WriteSpec(spec); err != nil {
					t.Fatal(err)
				}
			}
			if tt.console != nil {
				if err := os.MkdirAll(filepath.Join(dir, "microvm"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "microvm", "console.log"), []byte(*tt.console), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			got := vmFailure(dir, logPath)
			if tt.wantExact != "" && got != tt.wantExact {
				t.Fatalf("vmFailure = %q, want %q", got, tt.wantExact)
			}
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("vmFailure = %q, want it to contain %q", got, w)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(got, w) {
					t.Errorf("vmFailure = %q, must not contain %q", got, w)
				}
			}
			if strings.Contains(got, "no space left") && len(got) > 4<<10 {
				t.Errorf("vmFailure is %d bytes, want a concise message", len(got))
			}
			if strings.Contains(got, "docker.img") && !strings.Contains(got, filepath.Join(dir, "docker.img")) {
				t.Errorf("vmFailure = %q, want the full docker.img path", got)
			}
		})
	}
}

// TestVMFailureIgnoresStaleConsoleAfterHostENOSPC runs the real vm.Run into an
// early failure (an oversized existing data disk), so that the prior boot's
// guest console, which says the Docker filesystem is full, is dropped. The
// current attempt then fails with a host ENOSPC and must be reported as such.
func TestVMFailureIgnoresStaleConsoleAfterHostENOSPC(t *testing.T) {
	t.Parallel()
	const enospc = "no space left on device"
	dir, err := os.MkdirTemp("/tmp", "jlf-") // short path: unix socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	disk := filepath.Join(dir, "docker.img")
	f, err := os.Create(disk) //nolint:gosec // G304: disk inside the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(2 << 20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	console := filepath.Join(dir, "microvm", "console.log")
	if err := os.MkdirAll(filepath.Dir(console), 0o700); err != nil {
		t.Fatal(err)
	}
	stale := "level=fatal msg=\"docker: failed to mkdir /var/lib/docker/tmp: " + enospc + "\"\n" +
		"/dev/vdb             20463184  20463184         0 100% /var/lib/docker\n"
	if err := os.WriteFile(console, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", StateDir: dir, DiskSize: 1 << 20}
	if err := vm.WriteSpec(spec); err != nil {
		t.Fatal(err)
	}
	if err := vm.Run(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "cannot shrink") {
		t.Fatalf("vm.Run = %v, want the data disk shrink refusal", err)
	}
	// The current attempt's failure is the host's: truncating the disk hit ENOSPC.
	data, err := json.Marshal(vm.State{PID: 1, Error: "grow data disk: truncate " + disk + ": " + enospc})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(dir), data, 0o600); err != nil {
		t.Fatal(err)
	}

	got := vmFailure(dir, filepath.Join(dir, "supervisor.log"))
	for _, w := range []string{"grow data disk", "host", "no guest console evidence", "[vm] builder_disk"} {
		if !strings.Contains(got, w) {
			t.Errorf("vmFailure = %q, want it to contain %q", got, w)
		}
	}
	for _, w := range []string{"Docker data filesystem is full", "this is the guest filesystem, not the host", "level=fatal"} {
		if strings.Contains(got, w) {
			t.Errorf("vmFailure = %q, must not contain %q", got, w)
		}
	}
}

func TestVMFailureReadsAcrossConsoleRotations(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "supervisor.log")
	data, err := json.Marshal(vm.State{PID: 1, Error: "docker not ready"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(dir), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := vm.WriteSpec(vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", StateDir: dir, DiskSize: 20 << 30}); err != nil {
		t.Fatal(err)
	}
	console := vm.ConsoleLogPath(dir)
	if err := os.MkdirAll(filepath.Dir(console), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(console+".2", []byte("jailoc-init: step 1 failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(console+".1", []byte("jailoc-init: step 2 failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(console, []byte("jailoc-init: step 3 failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := vmFailure(dir, logPath)
	for _, want := range []string{"docker not ready", "step 1 failed", "step 2 failed", "step 3 failed", "console.log"} {
		if !strings.Contains(got, want) {
			t.Errorf("vmFailure = %q, want it to contain %q", got, want)
		}
	}
}

func TestVMStateAndCacheDiskSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		parse   func(string) (int64, error)
		size    string
		want    int64
		wantErr string
	}{
		{name: "state", parse: vmStateDiskSize, size: "10g", want: 10 << 30},
		{name: "cache", parse: vmCacheDiskSize, size: "20480m", want: 20 << 30},
		{name: "state below minimum", parse: vmStateDiskSize, size: "512m", wantErr: "state_disk"},
		{name: "cache invalid", parse: vmCacheDiskSize, size: "lots", wantErr: "cache_disk"},
		{name: "state empty", parse: vmStateDiskSize, size: "", wantErr: "state_disk"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.parse(tt.size)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || strings.Contains(err.Error(), "docker_disk") {
					t.Fatalf("size %q error = %v, want one naming %s only", tt.size, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("size %q = %d, %v, want %d", tt.size, got, err, tt.want)
			}
		})
	}
}

// Shares that cover the state directories or ~/.cache leave their disks out
// of a VM, which gives their device slots to shares.
func TestVMSharesLimitCoveredDisks(t *testing.T) {
	t.Parallel()
	cc, _ := agent.Lookup("claude")
	root := t.TempDir()
	mount := func(name, guestPath string) string {
		host := filepath.Join(root, name)
		if err := os.Mkdir(host, 0o750); err != nil {
			t.Fatal(err)
		}
		return host + ":" + guestPath
	}
	// claude keeps all its state in one directory.
	if len(cc.State) != 1 {
		t.Fatalf("claude has %d state directories, test expects 1", len(cc.State))
	}
	ws := &workspace.Resolved{Name: "w", Agent: cc, Mounts: []string{mount("state", cc.State[0].Path), mount("cache", guestUserCache)}}
	limit := vm.MaxShares(false, false)
	paths := make([]string, limit-2)
	for i := range paths {
		paths[i] = filepath.Join(root, fmt.Sprintf("p%02d", i))
		if err := os.Mkdir(paths[i], 0o750); err != nil {
			t.Fatal(err)
		}
	}
	ws.Paths = paths
	if _, err := vmShares(ws); err != nil {
		t.Fatalf("%d paths and 2 mounts without disks: %v", len(paths), err)
	}
	// Without the cache mount the VM has a cache disk and one share less.
	extra := filepath.Join(root, "extra")
	if err := os.Mkdir(extra, 0o750); err != nil {
		t.Fatal(err)
	}
	ws.Paths = append(slices.Clone(paths), extra)
	ws.Mounts = ws.Mounts[:1]
	if _, err := vmShares(ws); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("exceed the limit of %d", limit-1)) {
		t.Fatalf("%d paths and 1 mount with a cache disk: err = %v, want the limit error", len(ws.Paths), err)
	}
}

func TestSameVMSpecDetectsCABundleDigest(t *testing.T) {
	t.Parallel()
	base := vm.Spec{Kind: vm.KindBuilder, Workspace: "builder", CABundle: "/state/ca-bundle.pem", CABundleDigest: "aaaa"}
	tests := []struct {
		name string
		edit func(*vm.Spec)
		want bool
	}{
		{name: "identical", edit: func(*vm.Spec) {}, want: true},
		{name: "content changed at the same path", edit: func(s *vm.Spec) { s.CABundleDigest = "bbbb" }},
		{name: "bundle removed", edit: func(s *vm.Spec) { s.CABundle, s.CABundleDigest = "", "" }},
		{name: "build CA recorded", edit: func(s *vm.Spec) { s.BuildCA = "sha256:aaaa" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			other := base
			tt.edit(&other)
			if got := sameVMSpec(base, other); got != tt.want {
				t.Errorf("sameVMSpec = %v, want %v", got, tt.want)
			}
		})
	}
}

// fakeSupervisorEnv makes the test binary act as the detached supervisor that
// startSupervisor re-executes ("vm-supervise <state-dir>"): it reports a
// scripted state and never boots a VM. The value is the scenario.
const fakeSupervisorEnv = "JAILOC_TEST_FAKE_SUPERVISOR"

// fakeSupervisorGate is the file in the state directory that lets the
// "lockready" supervisor publish its ready state.
const fakeSupervisorGate = "gate"

// init runs before TestMain, so a fake supervisor never reaches the tests.
func init() {
	mode := os.Getenv(fakeSupervisorEnv)
	if mode == "" || len(os.Args) < 3 || os.Args[1] != "vm-supervise" {
		return
	}
	dir := os.Args[2]
	var st *vm.State
	var lock *os.File
	if len(os.Args) == 4 {
		// Like vm.Run, the supervisor owns the inherited start lock.
		var err error
		cmd := &cobra.Command{}
		cmd.Flags().Bool(inheritStartLockFlag, true, "")
		if lock, err = adoptStartLock(cmd, dir); err != nil || os.Args[3] != "--"+inheritStartLockFlag {
			os.Exit(5)
		}
		if flags, err := unix.FcntlInt(lock.Fd(), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
			os.Exit(6) // a broker or runner would inherit the lock
		}
	}
	switch mode {
	case "ready":
		st = &vm.State{PID: os.Getpid(), BrokerPID: 4242, Ready: true}
	case "fail", "lockfail":
		st = &vm.State{PID: os.Getpid(), Error: "boom"}
	case "lockready":
		if writeScriptedState(dir, &vm.State{PID: os.Getpid()}) != nil {
			os.Exit(4)
		}
		waitForFakeSupervisorGate(dir)
		st = &vm.State{PID: os.Getpid(), Ready: true}
	case "exit":
		os.Exit(3)
	}
	if st != nil && writeScriptedState(dir, st) != nil {
		os.Exit(4)
	}
	if mode == "lockready" {
		_ = lock.Close() // published: the start lock is not needed any more
	}
	if mode == "lockfail" {
		os.Exit(3)
	}
	time.Sleep(2 * time.Minute) // ends with SIGTERM from the test; the bound limits a leak
	os.Exit(0)
}

// waitForFakeSupervisorGate returns once the test creates the gate file in
// dir; the wait is bounded to two minutes.
func waitForFakeSupervisorGate(dir string) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		os.Exit(4)
	}
	defer func() { _ = root.Close() }()
	for range 2400 {
		if _, err := root.Stat(fakeSupervisorGate); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func writeScriptedState(dir string, st *vm.State) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err == nil {
		err = root.WriteFile(vm.StateFile("."), data, 0o600)
	}
	if closeErr := root.Close(); err == nil {
		err = closeErr
	}
	return err
}

// captureLifecycleLogs swaps the default logger for one that records every
// level including -vvv trace, so tests cannot run in parallel.
func captureLifecycleLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: logging.LevelTrace})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// fakeSupervisorSpec is a spec in a fresh state directory. The supervisor of
// scenario mode is a child of this test binary, stopped on cleanup through the
// PID it wrote to its own state.
func fakeSupervisorSpec(t *testing.T, mode string) vm.Spec {
	t.Helper()
	t.Setenv(fakeSupervisorEnv, mode)
	dir := t.TempDir()
	t.Cleanup(func() { _ = stopSupervisor(dir) })
	return vm.Spec{Kind: vm.KindWorkspace, Workspace: "lifecycle", StateDir: dir, MemoryMiB: 512}
}

func assertLogLine(t *testing.T, logs, level, msg string, attrs ...string) {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, "level="+level+" ") || !strings.Contains(line, "msg=\""+msg+"\"") {
			continue
		}
		ok := true
		for _, a := range attrs {
			ok = ok && strings.Contains(line, a)
		}
		if ok {
			return
		}
	}
	t.Errorf("no %s record %q with %q in:\n%s", level, msg, attrs, logs)
}

func TestSupervisorLifecycleLogs(t *testing.T) {
	logs := captureLifecycleLogs(t)
	spec := fakeSupervisorSpec(t, "ready")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	st, err := startSupervisor(ctx, spec, "VM for lifecycle", nil)
	if err != nil {
		t.Fatalf("startSupervisor: %v", err)
	}
	assertLogLine(t, logs.String(), "INFO", "supervisor spawned", "kind=workspace", "workspace=lifecycle", fmt.Sprintf("pid=%d", st.PID), "supervisor.log")
	assertLogLine(t, logs.String(), "INFO", "supervisor ready", "kind=workspace", "workspace=lifecycle", fmt.Sprintf("pid=%d", st.PID), "broker_pid=4242", "elapsed=")
	if strings.Index(logs.String(), `msg="supervisor spawned"`) > strings.Index(logs.String(), `msg="supervisor ready"`) {
		t.Errorf("ready logged before spawned:\n%s", logs)
	}

	logs.Reset()
	if _, err := startSupervisor(ctx, spec, "VM for lifecycle", nil); err != nil {
		t.Fatalf("reuse: %v", err)
	}
	assertLogLine(t, logs.String(), "DEBUG", "reusing running supervisor", "workspace=lifecycle", fmt.Sprintf("pid=%d", st.PID))
	for _, not := range []string{"supervisor spawned", "supervisor ready", "stopping supervisor"} {
		if strings.Contains(logs.String(), not) {
			t.Errorf("reuse logged %q:\n%s", not, logs)
		}
	}

	logs.Reset()
	changed := spec
	changed.MemoryMiB = 1024
	st2, err := startSupervisor(ctx, changed, "VM for lifecycle", nil)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	assertLogLine(t, logs.String(), "DEBUG", "restarting supervisor", "reason=\"configuration changed\"", fmt.Sprintf("pid=%d", st.PID))
	assertLogLine(t, logs.String(), "INFO", "stopping supervisor", fmt.Sprintf("pid=%d", st.PID))
	assertLogLine(t, logs.String(), "DEBUG", "supervisor stopped", fmt.Sprintf("pid=%d", st.PID), "elapsed=")
	assertLogLine(t, logs.String(), "INFO", "supervisor ready", fmt.Sprintf("pid=%d", st2.PID))
	if processAlive(st.PID) {
		t.Errorf("replaced supervisor %d still runs", st.PID)
	}
	if strings.Contains(logs.String(), "SIGKILL") {
		t.Errorf("graceful stop logged SIGKILL:\n%s", logs)
	}
	if strings.Contains(logs.String(), "spec=") {
		t.Errorf("lifecycle log serialized the spec:\n%s", logs)
	}

	logs.Reset()
	if err := stopSupervisor(spec.StateDir); err != nil {
		t.Fatalf("stopSupervisor: %v", err)
	}
	assertLogLine(t, logs.String(), "INFO", "stopping supervisor", fmt.Sprintf("pid=%d", st2.PID))
	if processAlive(st2.PID) {
		t.Errorf("supervisor %d still runs after stop", st2.PID)
	}

	logs.Reset()
	if err := stopSupervisor(spec.StateDir); err != nil {
		t.Fatalf("second stopSupervisor: %v", err)
	}
	if logs.Len() != 0 {
		t.Errorf("stopping an already stopped supervisor logged:\n%s", logs)
	}
}

func TestStartSupervisorNotReadyLogs(t *testing.T) {
	tests := []struct {
		name       string
		mode       string
		cancel     bool
		wantReason string
		wantSignal bool
	}{
		{name: "state error", mode: "fail", wantReason: `"supervisor reported error"`},
		{name: "exited", mode: "exit", wantReason: `"supervisor exited"`},
		{name: "canceled", mode: "hang", cancel: true, wantReason: `canceled`, wantSignal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureLifecycleLogs(t)
			spec := fakeSupervisorSpec(t, tt.mode)
			ctx, deadline := context.WithTimeout(t.Context(), 10*time.Second)
			defer deadline()
			if tt.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if _, err := startSupervisor(ctx, spec, "VM for lifecycle", nil); err == nil {
				t.Fatal("startSupervisor succeeded, want a failure")
			}
			assertLogLine(t, logs.String(), "INFO", "supervisor spawned", "workspace=lifecycle")
			assertLogLine(t, logs.String(), "DEBUG", "supervisor not ready", "workspace=lifecycle", "reason="+tt.wantReason, "elapsed=", "supervisor.log")
			if got := strings.Contains(logs.String(), "requested_signal=SIGTERM"); got != tt.wantSignal {
				t.Errorf("requested_signal logged = %v, want %v:\n%s", got, tt.wantSignal, logs)
			}
			if strings.Contains(logs.String(), "supervisor ready") || strings.Contains(logs.String(), "boom") {
				t.Errorf("failure logged a ready record or the returned error text:\n%s", logs)
			}
		})
	}
}

// waitUntil polls cond until it holds or the bounded wait ends.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startLockIsHeld(t *testing.T, stateDir string) func() bool {
	t.Helper()
	return func() bool {
		held, err := startLockHeld(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
}

// The start lock goes to the supervisor alone and stays visible after the
// starting process released its descriptor, until the supervisor is ready.
func TestStartSupervisorHandsOverStartLock(t *testing.T) {
	spec := fakeSupervisorSpec(t, "lockready")
	lock, err := holdStartLock(spec.StateDir, spec.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := startSupervisor(ctx, spec, "VM for lifecycle", lock)
		done <- err
	}()

	held := startLockIsHeld(t, spec.StateDir)
	waitUntil(t, "the supervisor to publish its first state", func() bool {
		st, err := vm.ReadState(spec.StateDir)
		return err == nil && st.PID != 0 && !st.Ready
	})
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if !held() {
		t.Fatal("start lock released with the starting process before the supervisor was ready")
	}
	if _, err := holdStartLock(spec.StateDir, spec.Workspace); err == nil {
		t.Fatal("holdStartLock() while the supervisor boots = nil error, want the second start refused")
	}
	if err := os.WriteFile(filepath.Join(spec.StateDir, fakeSupervisorGate), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("startSupervisor: %v", err)
	}
	waitUntil(t, "the ready supervisor to release the start lock", func() bool { return !held() })
}

func TestStartSupervisorStartLockFollowsFailure(t *testing.T) {
	spec := fakeSupervisorSpec(t, "lockfail")
	lock, err := holdStartLock(spec.StateDir, spec.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := startSupervisor(ctx, spec, "VM for lifecycle", lock); err == nil {
		t.Fatal("startSupervisor succeeded, want a failure")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the failed supervisor to release the start lock", func() bool { return !startLockIsHeld(t, spec.StateDir)() })
}

func TestCheckStartLock(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "workspaces", "app")
	lock, err := holdStartLock(stateDir, "app")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if got, err := checkStartLock(lock, stateDir); err != nil || got != lock {
		t.Errorf("checkStartLock(start lock file) = %v, %v; want it accepted", got, err)
	}

	other, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := checkStartLock(other, stateDir); err == nil {
		_ = got.Close()
		t.Error("checkStartLock(other file) = nil error, want it refused")
	}
	if _, err := checkStartLock(nil, stateDir); err == nil {
		t.Error("checkStartLock(nil) = nil error, want it refused")
	}
}

func TestRunningVMLogsStaleState(t *testing.T) {
	logs := captureLifecycleLogs(t)
	dir := t.TempDir()

	if st, err := runningVM(dir); st != nil || err != nil {
		t.Fatalf("runningVM without state = %v, %v", st, err)
	}
	if logs.Len() != 0 {
		t.Errorf("missing state logged:\n%s", logs)
	}

	data, err := json.Marshal(vm.State{PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vm.StateFile(dir), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := runningVM(dir); st != nil || err != nil {
		t.Fatalf("runningVM of a not ready VM = %v, %v", st, err)
	}
	assertLogLine(t, logs.String(), "DEBUG", "no running supervisor", fmt.Sprintf("pid=%d", os.Getpid()), "ready=false", "alive=true")
}
