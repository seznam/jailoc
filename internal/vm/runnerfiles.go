package vm

import (
	"path/filepath"

	microvm "github.com/stacklok/go-microvm"
)

// VMLogPath is the runner's stdout/stderr log. The pinned go-microvm libkrun
// backend sets it to filepath.Join(DataDir, "vm.log") (runner.Config.VMLogPath),
// for the data directory commonOptions gives it.
func VMLogPath(stateDir string) string { return filepath.Join(microVMDataDir(stateDir), "vm.log") }

// builderDisks lists the virtio-blk disks of a builder VM: its Docker data
// disk.
func builderDisks(spec Spec) []microvm.Disk {
	return []microvm.Disk{dockerDisk(spec.StateDir)}
}

// RunnerWritableFiles lists the exact regular files the VM runner of spec can
// write on the host, outside the virtio-fs shares and the boot root: its
// read-write virtio-blk disks (the same list the VM is started with,
// workspaceDisks or builderDisks) and vm.log, which the runner's sandbox
// grants as a literal path on both Linux (Landlock write) and macOS
// (Seatbelt literal). Files are not required to exist yet: the tmp disk and
// vm.log are created at boot.
//
// The console is deliberately absent. The runner's console output goes to a
// FIFO that startConsolePipe creates next to console.log, and the redacting
// reader on the host writes console.log itself; neither is a regular file the
// runner can write, so neither belongs to a regular-file inventory. A caller
// that needs the console endpoint (a non-regular grant) must get it from
// ConsoleLogPath and its own pipe path, not from this list.
func RunnerWritableFiles(spec Spec) []string {
	disks := workspaceDisks(spec)
	if spec.Kind != KindWorkspace {
		disks = builderDisks(spec)
	}
	files := make([]string, 0, len(disks)+1)
	for _, d := range disks {
		if !d.ReadOnly {
			files = append(files, d.HostPath)
		}
	}
	return append(files, VMLogPath(spec.StateDir))
}
