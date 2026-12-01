package vm

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/seznam/jailoc/internal/guest"
)

func TestRunnerWritableFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	vmLog := at("microvm/vm.log")
	allDisks := diskTmpSpec(dir, 1<<30)
	allDisks.Docker, allDisks.StateDisk, allDisks.CacheDisk = true, true, true
	tests := []struct {
		name string
		spec Spec
		want []string
	}{
		{"builder: docker disk and runner log", Spec{Kind: KindBuilder, StateDir: dir}, []string{at("docker.img"), vmLog}},
		{"builder ignores workspace-only flags", Spec{Kind: KindBuilder, StateDir: dir, StateDisk: true, CacheDisk: true}, []string{at("docker.img"), vmLog}},
		{"workspace without disks: runner log only", Spec{Kind: KindWorkspace, StateDir: dir}, []string{vmLog}},
		{"workspace docker disk", Spec{Kind: KindWorkspace, StateDir: dir, Docker: true}, []string{at("docker.img"), vmLog}},
		{"workspace memory tmp adds no disk", Spec{Kind: KindWorkspace, StateDir: dir, Guest: &guest.Config{Tmp: guest.TmpConfig{Storage: "memory"}}}, []string{vmLog}},
		{"workspace disk tmp", diskTmpSpec(dir, 1<<30), []string{at("tmp.img"), vmLog}},
		{"workspace state and cache", Spec{Kind: KindWorkspace, StateDir: dir, StateDisk: true, CacheDisk: true}, []string{at("state.img"), at("cache.img"), vmLog}},
		{"workspace all disks in attach order", allDisks, []string{at("docker.img"), at("tmp.img"), at("state.img"), at("cache.img"), vmLog}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := RunnerWritableFiles(tt.spec); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("RunnerWritableFiles = %v, want %v", got, tt.want)
			}
		})
	}
}

// The inventory names only regular files: neither the console FIFO the runner
// writes to (startConsolePipe) nor the host-written console log, which the
// runner never opens, is in it.
func TestRunnerWritableFilesExcludeConsole(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	spec := Spec{Kind: KindWorkspace, StateDir: dir}
	console := ConsoleLogPath(dir)
	for _, p := range RunnerWritableFiles(spec) {
		if p == console || p == consolePipePath(console) {
			t.Fatalf("RunnerWritableFiles lists console path %s", p)
		}
	}
}
