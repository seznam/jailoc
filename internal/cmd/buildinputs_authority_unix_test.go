//go:build darwin || linux

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestAdmissionStateShareBoundary(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{vm.KindWorkspace, vm.KindBuilder} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name   string
				share  string
				alias  string
				live   bool
				ro     bool
				refuse bool
			}{
				{name: "independent directory", share: "project"},
				{name: "read-only alias", share: "alias", alias: "state", ro: true},
				{name: "candidate root", share: "state", refuse: true},
				{name: "candidate ancestor", share: ".", refuse: true},
				{name: "candidate prospective path", share: "state/future/metadata", refuse: true},
				{name: "candidate alias descendant", share: "alias/future", alias: "state", refuse: true},
				{name: "live root", share: "state", live: true, refuse: true},
				{name: "live alias descendant", share: "alias/future", alias: "state", live: true, refuse: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					dir := realTempDir(t)
					root := filepath.Join(dir, "state")
					writeBuildInputTree(t, []string{root, filepath.Join(dir, "project")}, nil)
					if tc.alias != "" {
						if err := os.Symlink(tc.alias, filepath.Join(dir, "alias")); err != nil {
							t.Fatal(err)
						}
					}
					share := vm.Share{HostPath: filepath.Join(dir, tc.share), GuestPath: "/project", ReadOnly: tc.ro}
					shares := []vm.Share{share}
					if tc.live {
						fakeWorkspaceVM(t, root, "live", os.Getpid(), share)
						shares = nil
					}
					err := admitStateShareForTest(kind, root, shares)
					if tc.refuse {
						if err == nil {
							t.Fatal("admission accepted a writable share overlapping VM state")
						}
						assertContains(t, err.Error(), "overlaps the VM state directory")
					} else if err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

func TestAdmissionRelocatedVMState(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{false, true} {
		name := "candidate"
		if live {
			name = "live"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := realTempDir(t)
			outside := realTempDir(t)
			workspaces := filepath.Join(root, "workspaces")
			writeBuildInputTree(t, []string{workspaces}, nil)
			if err := os.Symlink(outside, filepath.Join(workspaces, name)); err != nil {
				t.Fatal(err)
			}
			if live {
				fakeWorkspaceVM(t, root, name, os.Getpid())
			}
			share := vm.Share{HostPath: filepath.Join(outside, "future"), GuestPath: "/project"}
			if err := admitStateShareForTest(vm.KindWorkspace, root, []vm.Share{share}); err == nil {
				t.Fatal("admission accepted a writable share inside relocated VM state")
			} else {
				assertContains(t, err.Error(), "overlaps the VM state directory")
			}
			share.ReadOnly = true
			if err := admitStateShareForTest(vm.KindWorkspace, root, []vm.Share{share}); err != nil {
				t.Fatalf("admission with read-only share and ordinary internal grants: %v", err)
			}
		})
	}
}

func TestAdmissionRejectsRedirectedInternalGrant(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{vm.KindWorkspace, vm.KindBuilder} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			root := realTempDir(t)
			grant := vm.GuestDataDir(filepath.Join(root, "workspaces", "candidate"))
			if kind == vm.KindBuilder {
				grant = vm.BuilderControlDir(sharedBuilderDir(root))
			}
			writeBuildInputTree(t, []string{filepath.Dir(grant)}, nil)
			state := filepath.Join(root, "workspaces", "candidate")
			if kind == vm.KindBuilder {
				state = sharedBuilderDir(root)
			}
			if err := os.Symlink(state, grant); err != nil {
				t.Fatal(err)
			}
			if err := admitStateShareForTest(kind, root, nil); err == nil {
				t.Fatal("admission accepted an internal grant redirected over its own state directory")
			} else {
				assertContains(t, err.Error(), "was redirected from trusted VM state")
			}
		})
	}
}

// TestAdmissionRejectsReplaceableStatePath pins that no component of the path
// of a VM state directory may lie in a read-write export, whichever VM it
// belongs to and whether it is a user share or a directory jailoc grants: the
// guest can repoint a symbolic link there or replace a directory that a ".."
// leaves, and the state directory then leads elsewhere than the checks
// resolved. A read-only share and the stable aliases around state are fine.
func TestAdmissionRejectsReplaceableStatePath(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{vm.KindWorkspace, vm.KindBuilder} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name   string
				holder string // "user", "grant" of the candidate or "live" VM
				detour bool
				ro     bool
				live   bool
				want   string
			}{
				{name: "candidate user share link", holder: "user", want: "runs through the symbolic link"},
				{name: "live user share link", holder: "user", live: true, want: "runs through the symbolic link"},
				{name: "candidate user share detour", holder: "user", detour: true, want: "which the guest can replace"},
				{name: "live user share detour", holder: "user", detour: true, live: true, want: "which the guest can replace"},
				{name: "read-only user share link", holder: "user", ro: true},
				{name: "read-only user share detour", holder: "user", detour: true, ro: true},
				{name: "candidate implicit grant link", holder: "grant", want: "runs through the symbolic link"},
				{name: "live implicit grant link", holder: "live", want: "runs through the symbolic link"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					dir := realTempDir(t)
					root := filepath.Join(dir, "state")
					real := filepath.Join(dir, "real")
					holder := filepath.Join(dir, "share")
					candidate := filepath.Join(root, "workspaces", "candidate")
					grant := vm.GuestDataDir(candidate)
					if kind == vm.KindBuilder {
						candidate = sharedBuilderDir(root)
						grant = vm.BuilderControlDir(candidate)
					}
					var shares []vm.Share
					switch tc.holder {
					case "grant":
						holder = grant
					case "live":
						holder = vm.GuestDataDir(filepath.Join(root, "workspaces", "live"))
						fakeWorkspaceVM(t, root, "live", os.Getpid())
					default:
						share := vm.Share{HostPath: holder, GuestPath: "/project", ReadOnly: tc.ro}
						if tc.live {
							fakeWorkspaceVM(t, root, "live", os.Getpid(), share)
						} else {
							shares = append(shares, share)
						}
					}
					writeBuildInputTree(t, []string{filepath.Join(root, "workspaces"), real, filepath.Join(holder, "sub")}, nil)
					// A state directory entry reaches the real directory through a
					// link below holder, or through a ".." that leaves holder/sub.
					via := filepath.Join(holder, "link")
					if tc.detour {
						via = holder + "/sub/../../real"
					} else if err := os.Symlink(real, via); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(via, filepath.Join(root, "workspaces", "relocated")); err != nil {
						t.Fatal(err)
					}
					err := admitStateShareForTest(kind, root, shares)
					if tc.want == "" {
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					if err == nil {
						t.Fatal("admission accepted a state path that a read-write export can replace")
					}
					assertContains(t, err.Error(), tc.want)
				})
			}
		})
	}
}

func admitStateShareForTest(kind, root string, shares []vm.Share) error {
	ws := &workspace.Resolved{Name: "candidate"}
	if kind == vm.KindBuilder {
		spec := vm.Spec{Kind: kind, StateDir: sharedBuilderDir(root), Shares: shares}
		return checkBuilderAdmission(&config.Config{}, ws, spec, vm.RunnerWritableFiles(spec), builderLabel(""), root)
	}
	spec := vm.Spec{Kind: kind, StateDir: filepath.Join(root, "workspaces", ws.Name)}
	return checkVMAdmission(&config.Config{}, ws, shares, vm.RunnerWritableFiles(spec), root)
}
