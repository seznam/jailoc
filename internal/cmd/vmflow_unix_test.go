//go:build darwin || linux

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/agent"
	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/docker"
	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
	"github.com/seznam/jailoc/internal/workspace"
)

func TestFormatImportProgress(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		p    vm.ImportProgress
		want string
	}{
		{name: "save starting", p: vm.ImportProgress{Phase: vm.PhaseSave}, want: "  ⠋ Exporting image from Docker… 3s"},
		{name: "save bytes", p: vm.ImportProgress{Phase: vm.PhaseSave, Bytes: 128 << 20}, want: "  ⠋ Exporting image from Docker (128 MiB)… 3s"},
		{name: "extract layers", p: vm.ImportProgress{Phase: vm.PhaseExtract, Layers: 2, Total: 5}, want: "  ⠋ Converting image layers (2/5)… 3s"},
		{name: "compose", p: vm.ImportProgress{Phase: vm.PhaseExtract}, want: "  ⠋ Linking image layers… 3s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := formatImportProgress('⠋', tt.p, 3); got != tt.want {
				t.Errorf("formatImportProgress = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		bytes int64
		want  string
	}{
		{name: "less than kibibyte", bytes: 511, want: "< 1 KiB"},
		{name: "kibibytes", bytes: 512 << 10, want: "512 KiB"},
		{name: "less than mebibyte", bytes: (1 << 20) - 1, want: "1023 KiB"},
		{name: "mebibytes", bytes: 128 << 20, want: "128 MiB"},
		{name: "gibibytes", bytes: 3 << 29, want: "1.5 GiB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := formatBytes(tt.bytes); got != tt.want {
				t.Errorf("formatBytes(%d) = %q, want %q", tt.bytes, got, tt.want)
			}
		})
	}
}

func TestImportProgressDisplayWritesOnlyForTerminal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		interactive bool
		want        string
	}{
		{name: "non-terminal"},
		{name: "terminal", interactive: true, want: "\r\x1b[2K  ⠋ Converting image layers (1/2)… 0s\r\x1b[2K"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			display := newImportProgressDisplay(&out, tt.interactive, func() int { return 80 })
			display.update(vm.ImportProgress{Phase: vm.PhaseExtract, Layers: 1, Total: 2})
			display.redraw()
			display.erase()
			if got := out.String(); got != tt.want {
				t.Errorf("display output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestImportProgressDisplayTruncatesToTerminalWidth(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	display := newImportProgressDisplay(&out, true, func() int { return 12 })
	display.update(vm.ImportProgress{Phase: vm.PhaseSave, Bytes: 128 << 20})
	display.redraw()
	if got, want := out.String(), "\r\x1b[2K  ⠋ Exporti…"; got != want {
		t.Errorf("display output = %q, want %q", got, want)
	}
}

func TestUseHostDocker(t *testing.T) {
	t.Parallel()
	unusable := errors.New("docker daemon architecture is x86_64, VMs need aarch64")
	tests := []struct {
		name      string
		builder   string
		isolated  bool
		forwardCA bool
		hostErr   error
		want      bool
		wantWhy   string
		wantErr   bool
		wantMsg   []string
	}{
		{name: "auto default uses host", builder: "", want: true, wantWhy: "host Docker available"},
		{name: "auto uses host", builder: config.BuilderAuto, want: true, wantWhy: "host Docker available"},
		{name: "auto falls back to vm", builder: config.BuilderAuto, hostErr: unusable, wantWhy: "host Docker unavailable"},
		{name: "docker uses host", builder: config.BuilderDocker, want: true, wantWhy: "host Docker available"},
		{name: "docker without host fails", builder: config.BuilderDocker, hostErr: unusable, wantErr: true},
		{name: "vm never uses host", builder: config.BuilderVM, wantWhy: `[vm] builder = "vm"`},
		{name: "isolated build uses its vm", builder: config.BuilderDocker, isolated: true, wantWhy: "isolated_build"},
		{name: "auto with CA routes to builder vm", builder: config.BuilderAuto, forwardCA: true, wantWhy: "ca_bundle"},
		{name: "default with CA routes to builder vm", builder: "", forwardCA: true, wantWhy: "ca_bundle"},
		{name: "vm with CA", builder: config.BuilderVM, forwardCA: true, wantWhy: `[vm] builder = "vm"`},
		{name: "docker with CA is rejected", builder: config.BuilderDocker, forwardCA: true, wantErr: true, wantMsg: []string{`builder = "auto"`, "ca_bundle = false"}},
		{name: "docker with CA and unusable host is rejected", builder: config.BuilderDocker, forwardCA: true, hostErr: unusable, wantErr: true, wantMsg: []string{"ca_bundle = false"}},
		{name: "isolated docker with CA is rejected", builder: config.BuilderDocker, isolated: true, forwardCA: true, wantErr: true, wantMsg: []string{`builder = "auto"`, "ca_bundle = false"}},
		{name: "isolated auto with CA uses its vm", builder: config.BuilderAuto, isolated: true, forwardCA: true, wantWhy: "isolated_build"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, why, err := useHostDocker(tt.builder, tt.isolated, tt.forwardCA, tt.hostErr)
			if (err != nil) != tt.wantErr || got != tt.want || why != tt.wantWhy {
				t.Fatalf("useHostDocker = %v, %q, %v; want %v, %q, error %v", got, why, err, tt.want, tt.wantWhy, tt.wantErr)
			}
			for _, msg := range tt.wantMsg {
				if !strings.Contains(err.Error(), msg) {
					t.Errorf("error %q does not mention %q", err, msg)
				}
			}
		})
	}
}

func TestWriteBuilderCABundle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pemData := []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
	ca, err := docker.NewBuildCA(pemData)
	if err != nil {
		t.Fatalf("NewBuildCA: %v", err)
	}
	want := filepath.Join(dir, caBundleFilename)

	got, err := writeBuilderCABundle(dir, ca)
	if err != nil {
		t.Fatalf("writeBuilderCABundle: %v", err)
	}
	if got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	content, err := os.ReadFile(want) //nolint:gosec // G304: test temp dir
	if err != nil {
		t.Fatalf("read bundle: %v", err)
	}
	if !bytes.Equal(content, pemData) {
		t.Errorf("bundle content = %q, want %q", content, pemData)
	}
	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("stat bundle: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("bundle mode = %o, want 600", perm)
	}

	got, err = writeBuilderCABundle(dir, nil)
	if err != nil {
		t.Fatalf("writeBuilderCABundle(nil): %v", err)
	}
	if got != "" {
		t.Errorf("path for nil CA = %q, want empty", got)
	}
	if _, err := os.Stat(want); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale bundle still present: %v", err)
	}

	// Removing an already absent bundle is not an error.
	if _, err := writeBuilderCABundle(dir, nil); err != nil {
		t.Errorf("second writeBuilderCABundle(nil): %v", err)
	}
}

func TestWorkspaceSpecWorkDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		paths []string
		want  string
	}{
		{name: "no paths uses guest home", want: "/home/agent"},
		{name: "paths use first", paths: []string{"/work/first", "/work/second"}, want: "/work/first"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := &workspace.Resolved{Name: "test", Paths: tt.paths, CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "10g", CacheDisk: "20g"}
			spec, err := workspaceSpec(t.Context(), ws, vmRuntimeFiles{}, "image", nil, nil, nil)
			if err != nil {
				t.Fatalf("workspaceSpec: %v", err)
			}
			if spec.Guest.WorkDir != tt.want {
				t.Errorf("WorkDir = %q, want %q", spec.Guest.WorkDir, tt.want)
			}
		})
	}
}

func TestSecretsPayload(t *testing.T) {
	t.Parallel()
	ws := &workspace.Resolved{
		Name: "ws",
		Env:  []string{"PLAIN=1"},
		Secrets: []workspace.ResolvedSecret{
			{Name: "TOKEN", Kind: workspace.SecretKindEnv, FromCommand: "echo env-value"},
			{Name: "netrc", Kind: workspace.SecretKindFile, FromCommand: "echo file-value"},
		},
	}
	spec := vm.Spec{SSHAgent: "/tmp/agent.sock", Guest: &guest.Config{CABundle: "/ca.pem"}}
	got, err := secretsPayload(context.Background(), ws, spec, false)
	if err != nil {
		t.Fatalf("secretsPayload: %v", err)
	}
	wantEnv := []string{"PLAIN=1", "SSH_AUTH_SOCK=" + guest.SSHAgentSocket, "NODE_USE_SYSTEM_CA=1", "TOKEN=env-value"}
	wantEnv = append(wantEnv, caBundleEnv()...)
	if !slices.Equal(got.Env, wantEnv) {
		t.Errorf("Env = %q, want %q", got.Env, wantEnv)
	}
	if len(got.Files) != 1 || string(got.Files["netrc"]) != "file-value\n" {
		t.Errorf("Files = %q, want only netrc with the command output", got.Files)
	}
}

func TestSecretsPayloadCABundleEnv(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		env      []string
		caBundle string
		want     map[string]string
		absent   []string
	}{
		{
			name:     "no bundle",
			absent:   append([]string{"NODE_USE_SYSTEM_CA"}, guest.CABundleVars...),
			caBundle: "",
		},
		{
			name:     "bundle",
			caBundle: "/etc/jailoc/ca-bundle.pem",
			want: map[string]string{
				"NODE_USE_SYSTEM_CA":  "1",
				"NODE_EXTRA_CA_CERTS": guest.SystemCABundle,
				"SSL_CERT_FILE":       guest.SystemCABundle,
				"REQUESTS_CA_BUNDLE":  guest.SystemCABundle,
				"GIT_SSL_CAINFO":      guest.SystemCABundle,
			},
		},
		{
			name:     "workspace env wins",
			env:      []string{"REQUESTS_CA_BUNDLE=/custom.pem"},
			caBundle: "/etc/jailoc/ca-bundle.pem",
			want: map[string]string{
				"REQUESTS_CA_BUNDLE": "/custom.pem",
				"SSL_CERT_FILE":      guest.SystemCABundle,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := &workspace.Resolved{Name: "ws", Env: tt.env}
			spec := vm.Spec{Guest: &guest.Config{CABundle: tt.caBundle}}
			got, err := secretsPayload(context.Background(), ws, spec, false)
			if err != nil {
				t.Fatalf("secretsPayload: %v", err)
			}
			values := map[string][]string{}
			for _, e := range got.Env {
				k, v, _ := strings.Cut(e, "=")
				values[k] = append(values[k], v)
			}
			for k, v := range tt.want {
				if !slices.Equal(values[k], []string{v}) {
					t.Errorf("%s = %q, want exactly %q", k, values[k], v)
				}
			}
			for _, k := range tt.absent {
				if _, ok := values[k]; ok {
					t.Errorf("%s set without a CA bundle", k)
				}
			}
		})
	}
}

func TestStatusRestartChanges(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "ws", Agent: agent.Harness{Name: "opencode"}, CPU: 2, Memory: "4g", ProtectGit: true}
	matching := vm.Spec{Agent: "opencode", CPUs: 2, MemoryMiB: 4096, GuestProtocol: guest.Protocol, Guest: &guest.Config{NoPrivilegeEscalation: true}}
	if got := statusRestartChanges(ws, matching); len(got) != 0 {
		t.Errorf("matching spec: got %v, want no changes", got)
	}
	if got := statusRestartChanges(ws, vm.Spec{GuestProtocol: guest.Protocol, Guest: &guest.Config{NoPrivilegeEscalation: true}, CPUs: 2, MemoryMiB: 4096}); len(got) != 0 {
		t.Errorf("spec without agent: got %v, want no changes (opencode is the default)", got)
	}
	changed := vm.Spec{Agent: "claude", CPUs: 4, MemoryMiB: 2048, Docker: true, Profile: "work", GuestProtocol: guest.Protocol, Guest: &guest.Config{IPv6: true}}
	want := []string{"profile", "cpu", "memory", "enable_docker", "protect_git", "network.ipv6", "agent"}
	if got := statusRestartChanges(ws, changed); !slices.Equal(got, want) {
		t.Errorf("changed spec: got %v, want %v", got, want)
	}
	dockerWS := *ws
	dockerWS.EnableDocker = true
	dockerWS.DockerDisk = "40g"
	dockerSpec := matching
	dockerSpec.Docker = true
	if got := statusRestartChanges(&dockerWS, dockerSpec); !slices.Equal(got, []string{"docker_disk"}) {
		t.Errorf("grown disk: got %v, want [docker_disk]", got)
	}
	dockerWS.DockerDisk = "20g"
	if got := statusRestartChanges(&dockerWS, dockerSpec); len(got) != 0 {
		t.Errorf("default disk against a spec without disk_size: got %v, want no changes", got)
	}
	otherBinary := matching
	otherBinary.GuestBinary = "/other/jailoc-guest"
	if got := statusRestartChanges(ws, otherBinary); len(got) != 0 {
		t.Errorf("guest of another version with the same protocol: got %v, want no changes", got)
	}
	matching.GuestProtocol = 0
	// Guests before protocol 2 enable IPv6 whatever the spec says.
	if got := statusRestartChanges(ws, matching); !slices.Equal(got, []string{"network.ipv6", "the upgraded jailoc guest"}) {
		t.Errorf("guest with another protocol: got %v", got)
	}
	omo, ok := agent.Lookup("omo")
	if !ok {
		t.Fatal("omo harness not found")
	}
	omoWS := &workspace.Resolved{Name: "omo", Agent: omo, CPU: 2, Memory: "4g"}
	oldOmoSpec := vm.Spec{Agent: "omo", CPUs: 2, MemoryMiB: 4096, GuestProtocol: guest.Protocol, Guest: &guest.Config{}}
	if got := statusRestartChanges(omoWS, oldOmoSpec); !slices.Equal(got, []string{"tmpfs mounts"}) {
		t.Errorf("omo spec without tmpfs: got %v, want [tmpfs mounts]", got)
	}
	newOmoSpec := oldOmoSpec
	newOmoSpec.Guest = &guest.Config{Tmpfs: []string{"/home/agent/.omo/agent/rpc"}}
	if got := statusRestartChanges(omoWS, newOmoSpec); len(got) != 0 {
		t.Errorf("omo spec with matching tmpfs: got %v, want no changes", got)
	}
	chromeWS := *ws
	chromeWS.Desktop = workspace.Desktop{Enable: true, Chrome: true, ChromeVersion: "158.0.8127.107"}
	chromeSpec := matching
	chromeSpec.GuestProtocol = guest.Protocol
	chromeSpec.Guest = &guest.Config{NoPrivilegeEscalation: true, Desktop: &guest.Desktop{Chrome: true}}
	chromeSpec.ChromeVersion = "158.0.8127.107"
	if got := statusRestartChanges(&chromeWS, chromeSpec); len(got) != 0 {
		t.Errorf("matching Chrome version: got %v, want no changes", got)
	}
	chromeWS.Desktop.ChromeVersion = "159.0.1.2"
	if got := statusRestartChanges(&chromeWS, chromeSpec); !slices.Equal(got, []string{"desktop.chrome_version"}) {
		t.Errorf("new Chrome version: got %v, want [desktop.chrome_version]", got)
	}
}

func TestConfigLabel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "ws", Agent: agent.Harness{Name: "opencode"}, CPU: 2, Memory: "4g"}
	running := vm.Spec{Agent: "opencode", CPUs: 2, MemoryMiB: 4096, GuestProtocol: guest.Protocol}
	if got := configLabel(ws, running, false); got != "up to date" {
		t.Errorf("unchanged: got %q", got)
	}
	if got, want := configLabel(ws, running, true), "changed since the VM started; `jailoc reload ws` applies it"; got != want {
		t.Errorf("changed: got %q, want %q", got, want)
	}
	running.CPUs = 1
	if got, want := configLabel(ws, running, true), "`jailoc restart ws` needed for cpu; this ends running sessions"; got != want {
		t.Errorf("restart: got %q, want %q", got, want)
	}
}

func TestStatusLabels(t *testing.T) {
	t.Parallel()
	stopped := time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"never started", stoppedLabel(nil), "stopped (never started)"},
		{"killed", stoppedLabel(&vm.State{PID: 42, Ready: true}), "stopped (supervisor pid 42 exited unexpectedly)"},
		{"stopped", stoppedLabel(&vm.State{Updated: stopped}), "stopped since " + stopped.Local().Format(time.RFC3339)},
		{"uptime seconds", formatUptime(30 * time.Second), "less than a minute"},
		{"uptime minutes", formatUptime(5*time.Minute + 20*time.Second), "5m"},
		{"uptime hours", formatUptime(26*time.Hour + 3*time.Minute), "26h3m"},
		{"resources", resourcesLabel(vm.Spec{CPUs: 2, MemoryMiB: 4096}), "2 CPUs, 4096 MiB memory"},
		{"resources docker", resourcesLabel(vm.Spec{CPUs: 2, MemoryMiB: 4096, Docker: true}), "2 CPUs, 4096 MiB memory, 20 GiB Docker disk"},
		{"resources docker disk", resourcesLabel(vm.Spec{CPUs: 2, MemoryMiB: 4096, Docker: true, DiskSize: 64 << 30}), "2 CPUs, 4096 MiB memory, 64 GiB Docker disk"},
		{"sessions", sessionsLabel(2, 0), "2"},
		{"sessions attached", sessionsLabel(2, 1), "2 (1 attached)"},
		{"agent", agentLabel(&workspace.Resolved{Agent: agent.Harness{Name: "claude", Package: "@anthropic-ai/claude-code", Version: "2.1.318"}, AgentInstall: true}), "claude (@anthropic-ai/claude-code@2.1.318)"},
		{"agent args", agentLabel(&workspace.Resolved{Agent: agent.Harness{Name: "omo", Package: "omo-ai"}, AgentInstall: true, AgentArgs: []string{"--model", "x"}}), "omo (omo-ai@latest), args: --model x"},
		{"agent release", agentLabel(&workspace.Resolved{Agent: agent.Harness{Name: "agy", Version: "1.5.0", Release: &agent.Release{Repo: "google-antigravity/antigravity-cli"}}, AgentInstall: true}), "agy (google-antigravity/antigravity-cli@1.5.0)"},
		{"agent Python package", agentLabel(&workspace.Resolved{Agent: agent.Harness{Name: "vibe", Version: "3.2.1", PyPI: &agent.PyPI{Package: "mistral-vibe"}}, AgentInstall: true}), "vibe (mistral-vibe==3.2.1)"},
		{"agent pypi", agentLabel(&workspace.Resolved{Agent: agent.Harness{Name: "freehand", Version: "0.1.6", PyPI: &agent.PyPI{Package: "freehand-ai"}}, AgentInstall: true}), "freehand (freehand-ai==0.1.6)"},
		{"agent from image", agentLabel(&workspace.Resolved{Agent: agent.Harness{Name: "opencode", Package: "@opencode/cli"}}), "opencode (installed by the image)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.got != tt.want {
				t.Errorf("got %q, want %q", tt.got, tt.want)
			}
		})
	}
}

func TestLargeImageWarning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		layers int
		size   int64
		want   string
	}{
		{name: "small", layers: largeImageLayers, size: largeImageBytes},
		{name: "many layers", layers: 30, size: 1 << 30, want: "image img has 30 layers; converting"},
		{name: "large", layers: 10, size: 6 << 30, want: "image img has 6 GiB; converting"},
		{name: "both", layers: 25, size: 7 << 30, want: "image img has 25 layers and 7 GiB; converting"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := largeImageWarning("image img has", tt.layers, tt.size)
			if tt.want == "" {
				if got != "" {
					t.Errorf("largeImageWarning = %q, want none", got)
				}
				return
			}
			assertContains(t, got, tt.want)
		})
	}
}

func TestDockerfileBase(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		chain []string
		want  string
	}{
		{name: "image used as is", chain: []string{"img"}},
		{name: "no workspace Dockerfile", chain: []string{"base", "agent", "agent"}, want: "agent"},
		{name: "workspace Dockerfile", chain: []string{"base", "docker", "agent", "overlay"}, want: "agent"},
		{name: "Dockerfile on defaults image", chain: []string{"defaults", "overlay"}, want: "defaults"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := dockerfileBase(tt.chain); got != tt.want {
				t.Errorf("dockerfileBase(%v) = %q, want %q", tt.chain, got, tt.want)
			}
		})
	}
}

func TestImportPhases(t *testing.T) {
	t.Parallel()
	start := time.Unix(1000, 0)
	p := importPhases{start: start}
	p.update(vm.ImportProgress{Phase: vm.PhaseSave, Bytes: 512}, start.Add(time.Second))
	p.update(vm.ImportProgress{Phase: vm.PhaseExtract, Total: 3}, start.Add(4*time.Second))
	p.update(vm.ImportProgress{Phase: vm.PhaseExtract, Layers: 3, Total: 3}, start.Add(9*time.Second))
	if !p.converting.Equal(start.Add(4*time.Second)) || p.bytes != 512 || p.layers != 3 {
		t.Errorf("phases = %+v, want conversion from 4s with 512 bytes and 3 layers", p)
	}
}

func TestLogsVM(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "logs"}
	stateDir := vmStateDir(ws.Name)

	var out bytes.Buffer
	if err := logsVM(context.Background(), ws, false, &out); err == nil {
		t.Fatal("logsVM succeeded without logs")
	}

	// `jailoc up` failed before the VM started.
	writeLogFile(t, upLogPath(stateDir), "up\n")
	out.Reset()
	if err := logsVM(context.Background(), ws, false, &out); err != nil || out.String() != "up\n" {
		t.Fatalf("logsVM = %q, %v; want the up log", out.String(), err)
	}

	writeLogFile(t, filepath.Join(stateDir, "supervisor.log"), "supervisor\n")
	writeLogFile(t, filepath.Join(stateDir, "microvm", "console.log.2"), "console2\n")
	writeLogFile(t, filepath.Join(stateDir, "microvm", "console.log.1"), "console1\n")
	writeLogFile(t, filepath.Join(stateDir, "microvm", "console.log"), "console\n")
	out.Reset()
	if err := logsVM(context.Background(), ws, false, &out); err != nil || out.String() != "up\nsupervisor\nconsole2\nconsole1\nconsole\n" {
		t.Fatalf("logsVM = %q, %v; want the up, supervisor and rotated console logs in order", out.String(), err)
	}
}

func writeLogFile(t *testing.T, name, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunUpVMLogsFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{
		Name:    "fails",
		Env:     []string{"TOKEN=x"},
		Secrets: []workspace.ResolvedSecret{{Name: "TOKEN", Kind: workspace.SecretKindEnv}},
	}
	if err := runUpVM(context.Background(), &config.Config{}, ws); err == nil {
		t.Fatal("runUpVM succeeded with a colliding secret")
	}
	data, err := os.ReadFile(upLogPath(vmStateDir(ws.Name)))
	if err != nil {
		t.Fatal(err)
	}
	assertContains(t, string(data), `msg="up failed" workspace=fails error="validate secrets for workspace \"fails\": env secret \"TOKEN\" collides`)
}

func TestLogsVMFollowsUp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "follow"}
	stateDir := vmStateDir(ws.Name)
	upLog := upLogPath(stateDir)
	supervisor := filepath.Join(stateDir, "supervisor.log")
	console := filepath.Join(stateDir, "microvm", "console.log")
	// The logs of a VM that ran before.
	writeLogFile(t, upLog, "old up records\n")
	writeLogFile(t, supervisor, "old supervisor records\n")
	writeLogFile(t, console, "old console output\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- logsVM(ctx, ws, true, out) }()

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for strings.Count(out.String(), want) != 1 {
			if time.Now().After(deadline) {
				t.Fatalf("output %q does not hold %q once", out.String(), want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	appendLog := func(name, data string) {
		t.Helper()
		f, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: test temp dir
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if _, err := f.WriteString(data); err != nil {
			t.Fatal(err)
		}
	}
	waitFor("old up records\nold supervisor records\nold console output\n")

	// The next `jailoc up` truncates its log, builds the image and starts
	// the VM, which starts its logs afresh, and then logs more steps.
	writeLogFile(t, upLog, "resolve\n")
	waitFor("resolve\n")
	appendLog(upLog, "build\n")
	waitFor("resolve\nbuild\n")
	writeLogFile(t, supervisor, "vm started\n")
	writeLogFile(t, console, "boot\n")
	waitFor("vm started\n")
	waitFor("boot\n")
	appendLog(upLog, "deliver secrets\n")
	appendLog(console, "ready\n")
	// Lines of different logs interleave in the order they are polled.
	waitFor("deliver secrets\n")
	waitFor("ready\n")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("logsVM: %v", err)
	}
}

func TestLogsVMBuilder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	shared := &workspace.Resolved{Name: "shared"}
	isolated := &workspace.Resolved{Name: "isolated", IsolatedBuild: true}
	sharedLog := filepath.Join(builderStateDir(shared), "supervisor.log")
	isolatedLog := filepath.Join(builderStateDir(isolated), "supervisor.log")
	// Each workspace has the other kind of builder log as a decoy: the shared
	// log for the isolated one.
	decoyInShared := filepath.Join(vmStateDir(shared.Name), "builder", "supervisor.log")
	writeLogFile(t, sharedLog, "shared one\nshared two\n")
	writeLogFile(t, decoyInShared, "decoy isolated\n")
	writeLogFile(t, isolatedLog, "isolated one\n")

	logs := func(ws *workspace.Resolved) (string, error) {
		t.Helper()
		var out bytes.Buffer
		err := logsVM(context.Background(), ws, false, &out)
		return out.String(), err
	}

	// A builder log alone is no evidence that the workspace started, unless
	// it is the workspace's own.
	if out, err := logs(shared); err == nil {
		t.Fatalf("logsVM = %q, nil; want the no VM logs error with only the shared builder log", out)
	}
	if out, err := logs(isolated); err != nil || out != "[builder] isolated one\n" {
		t.Fatalf("logsVM = %q, %v; want the isolated builder log", out, err)
	}

	for _, ws := range []*workspace.Resolved{shared, isolated} {
		stateDir := vmStateDir(ws.Name)
		writeLogFile(t, upLogPath(stateDir), "up\n")
		writeLogFile(t, filepath.Join(stateDir, "supervisor.log"), "supervisor\n")
		writeLogFile(t, filepath.Join(stateDir, "microvm", "console.log"), "console\n")
	}
	if out, err := logs(shared); err != nil || out != "up\n[shared builder] shared one\n[shared builder] shared two\nsupervisor\nconsole\n" {
		t.Fatalf("logsVM = %q, %v; want the shared builder log between up and supervisor logs", out, err)
	}
	if out, err := logs(isolated); err != nil || out != "up\n[builder] isolated one\nsupervisor\nconsole\n" {
		t.Fatalf("logsVM = %q, %v; want the isolated builder log between up and supervisor logs", out, err)
	}

	// Without a builder log the output is what it was.
	if err := os.Remove(sharedLog); err != nil {
		t.Fatal(err)
	}
	if out, err := logs(shared); err != nil || out != "up\nsupervisor\nconsole\n" {
		t.Fatalf("logsVM = %q, %v; want no builder lines", out, err)
	}
}

func TestLogsVMFollowsBuilder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "follow-builder", IsolatedBuild: true}
	upLog := upLogPath(vmStateDir(ws.Name))
	builderLog := filepath.Join(builderStateDir(ws), "supervisor.log")
	writeLogFile(t, upLog, "up\n")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- logsVM(ctx, ws, true, out) }()

	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for strings.Count(out.String(), want) != 1 {
			if time.Now().After(deadline) {
				t.Fatalf("output %q does not hold %q once", out.String(), want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	appendLog := func(data string) {
		t.Helper()
		f, err := os.OpenFile(builderLog, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: test temp dir
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if _, err := f.WriteString(data); err != nil {
			t.Fatal(err)
		}
	}
	waitFor("up\n")

	// The builder log appears after the follower started; a line written in
	// parts is prefixed once.
	writeLogFile(t, builderLog, "start\npart")
	waitFor("[builder] start\n[builder] part")
	appendLog("ial\nnext\n")
	waitFor("[builder] partial\n[builder] next\n")

	// The next build truncates the log and starts it afresh.
	writeLogFile(t, builderLog, "again\n")
	waitFor("[builder] again\n")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("logsVM: %v", err)
	}
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

func TestPrefixWriter(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	w := &prefixWriter{w: &out, prefix: "[p] "}
	for _, part := range []string{"a", "b\nc", "", "d\n\ne", "\n"} {
		if n, err := w.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatalf("Write(%q) = %d, %v; want %d, nil", part, n, err, len(part))
		}
	}
	if got, want := out.String(), "[p] ab\n[p] cd\n[p] \n[p] e\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}

	want := errors.New("closed")
	failing := &prefixWriter{w: errWriter{err: want}, prefix: "[p] "}
	if _, err := failing.Write([]byte("x\n")); !errors.Is(err, want) {
		t.Fatalf("Write error = %v, want %v", err, want)
	}
}

// syncBuffer is a bytes.Buffer that one goroutine writes while another
// reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWorkspaceSpecTmpfs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	omo, ok := agent.Lookup("omo")
	if !ok {
		t.Fatal("omo harness not found")
	}
	claude, ok := agent.Lookup("claude")
	if !ok {
		t.Fatal("claude harness not found")
	}

	tests := []struct {
		name  string
		agent agent.Harness
		want  []string
	}{
		{"omo", omo, []string{"/home/agent/.omo/agent/rpc"}},
		{"claude", claude, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := &workspace.Resolved{
				Name:       "test-" + tt.name,
				Agent:      tt.agent,
				CPU:        2,
				Memory:     "4g",
				DockerDisk: "20g", StateDisk: "10g", CacheDisk: "20g",
			}
			spec, err := workspaceSpec(context.Background(), ws, vmRuntimeFiles{}, "img:latest", nil, nil, nil)
			if err != nil {
				t.Fatalf("workspaceSpec: %v", err)
			}
			if !slices.Equal(spec.Guest.Tmpfs, tt.want) {
				t.Fatalf("Guest.Tmpfs = %q, want %q", spec.Guest.Tmpfs, tt.want)
			}
		})
	}
}

func TestWorkspaceSpecProxy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		proxy     []workspace.ProxyRoute
		wantPorts []uint16 // nil: a relay that allows no port
	}{
		{name: "none"},
		{
			name:      "proxy routes",
			proxy:     []workspace.ProxyRoute{{Name: "api", Port: 8080}, {Name: "app", Port: 3000}},
			wantPorts: []uint16{3000, 8080},
		},
		{
			name:      "proxy routes with a shared port",
			proxy:     []workspace.ProxyRoute{{Name: "a", Port: 3000}, {Name: "b", Port: 3000}, {Name: "c", Port: 6080}},
			wantPorts: []uint16{3000, 6080},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := &workspace.Resolved{Name: "test", CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "10g", CacheDisk: "20g", Proxy: tt.proxy}
			spec, err := workspaceSpec(t.Context(), ws, vmRuntimeFiles{}, "image", nil, nil, nil)
			if err != nil {
				t.Fatalf("workspaceSpec: %v", err)
			}
			// Every workspace VM runs the relay, so a reload can add routes.
			if spec.Guest.ProxyRelay == nil || !slices.Equal(spec.Guest.ProxyRelay.Ports, tt.wantPorts) {
				t.Errorf("Guest.ProxyRelay = %+v, want ports %v", spec.Guest.ProxyRelay, tt.wantPorts)
			}
		})
	}
}

func TestStatusRestartChangesProxy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := vm.Spec{Agent: "opencode", CPUs: 2, MemoryMiB: 4096, GuestProtocol: guest.Protocol}
	ws := &workspace.Resolved{Name: "ws", Agent: agent.Harness{Name: "opencode"}, CPU: 2, Memory: "4g"}
	tests := []struct {
		name    string
		proxy   []workspace.ProxyRoute
		running guest.Config
		// want is what a guest that cannot replace its relay allowlist
		// needs a restart for; a guest that can needs none (a reload applies
		// the change).
		want []string
	}{
		{name: "none"},
		{name: "proxy added", proxy: []workspace.ProxyRoute{{Name: "app", Port: 3000}}, want: []string{"proxy"}},
		{
			name: "proxy port changed", proxy: []workspace.ProxyRoute{{Name: "app", Port: 3001}},
			running: guest.Config{ProxyRelay: &guest.ProxyRelay{Ports: []uint16{3000}}}, want: []string{"proxy"},
		},
		{
			name: "proxy renamed on the same port", proxy: []workspace.ProxyRoute{{Name: "other", Port: 3000}},
			running: guest.Config{ProxyRelay: &guest.ProxyRelay{Ports: []uint16{3000}}},
		},
		{
			name: "proxy removed", running: guest.Config{ProxyRelay: &guest.ProxyRelay{Ports: []uint16{3000}}}, want: []string{"proxy"},
		},
	}
	for _, tt := range tests {
		w := *ws
		w.Proxy = tt.proxy
		running := base
		g := tt.running
		running.Guest = &g
		if got := statusRestartChanges(&w, running); len(got) != 0 {
			t.Errorf("%s: live proxy guest: got %v, want no restart", tt.name, got)
		}
		old := running
		old.GuestProtocol = liveProxyGuestProtocol - 1
		wantOld := append(slices.Clone(tt.want), "the upgraded jailoc guest")
		if got := statusRestartChanges(&w, old); !slices.Equal(got, wantOld) {
			t.Errorf("%s: old guest: got %v, want %v", tt.name, got, wantOld)
		}
	}
}

func TestDeliverSecretsRegistersConsoleRedactionFirst(t *testing.T) {
	t.Parallel()
	// Unix socket paths are limited to about 100 bytes, so the state dir
	// lives directly under /tmp.
	stateDir, err := os.MkdirTemp("/tmp", "jlc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	ln, err := net.Listen("unix", filepath.Join(stateDir, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan []string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		var vals []string
		if err := json.NewDecoder(c).Decode(&vals); err != nil {
			return
		}
		got <- vals
		_, _ = io.WriteString(c, "ok\n")
	}()

	payload := guest.Secrets{Env: []string{"API_TOKEN=delivered-secret-value"}}
	// The state dir has no SSH keys, so delivery to the guest fails after the
	// supervisor has received the values.
	if err := deliverSecrets(context.Background(), stateDir, payload); err == nil {
		t.Fatal("deliverSecrets() = nil, want SSH error")
	}
	select {
	case vals := <-got:
		if !slices.Contains(vals, "delivered-secret-value") {
			t.Errorf("console redactor got %q, want delivered-secret-value", vals)
		}
	default:
		t.Fatal("deliverSecrets did not register secret values for console redaction")
	}
}

func TestDeliverSecretsFailsWhenConsoleRedactionRejects(t *testing.T) {
	t.Parallel()
	stateDir, err := os.MkdirTemp("/tmp", "jlc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	ln, err := net.Listen("unix", filepath.Join(stateDir, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c.Close()
	}()

	payload := guest.Secrets{Env: []string{"API_TOKEN=delivered-secret-value"}}
	err = deliverSecrets(context.Background(), stateDir, payload)
	if err == nil || !strings.Contains(err.Error(), "console redaction") {
		t.Fatalf("deliverSecrets() = %v, want console redaction error", err)
	}
}

func TestLogTailFollowsDoubleRotation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	base := filepath.Join(dir, "console.log")
	backups := []string{base + ".2", base + ".1"}
	rotate := func(next string) {
		t.Helper()
		_ = os.Remove(backups[0])
		if err := os.Rename(backups[1], backups[0]); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err := os.Rename(base, backups[1]); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(base, []byte(next), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(base, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tail := &logTail{path: base, backups: backups}
	t.Cleanup(tail.close)
	var out bytes.Buffer
	if err := tail.copy(&out); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(base, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: test temp dir
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("a2\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	rotate("b\n")
	rotate("c\n")
	if err := tail.copy(&out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "a\na2\nb\nc\n"; got != want {
		t.Fatalf("followed output = %q, want %q", got, want)
	}
}

func TestWorkspaceSpecStateAndCacheDisks(t *testing.T) {
	t.Parallel()
	oc, _ := agent.Lookup("opencode1")
	ephemeral := config.EphemeralProfile()
	tests := []struct {
		name          string
		profile       *config.Profile
		shares        []vm.Share
		wantState     bool
		wantDirs      []string
		wantEphemeral bool
		wantCache     bool
	}{
		{name: "defaults", wantState: true, wantDirs: []string{"opencode-data", "opencode-state", "opencode1-omo"}, wantCache: true},
		{name: "ephemeral profile", profile: &ephemeral, wantState: true, wantDirs: []string{"opencode-data", "opencode-state", "opencode1-omo"}, wantEphemeral: true, wantCache: true},
		{name: "cache share", shares: []vm.Share{{GuestPath: guestUserCache}}, wantState: true, wantDirs: []string{"opencode-data", "opencode-state", "opencode1-omo"}},
		{name: "every directory shared", shares: func() []vm.Share {
			out := []vm.Share{{GuestPath: guestUserCache}}
			for _, d := range oc.State {
				out = append(out, vm.Share{GuestPath: d.Path})
			}
			return out
		}()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := &workspace.Resolved{Name: "test", Agent: oc, AgentProfile: tt.profile, CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "12g", CacheDisk: "30g"}
			spec, err := workspaceSpec(t.Context(), ws, vmRuntimeFiles{}, "image", tt.shares, nil, nil)
			if err != nil {
				t.Fatalf("workspaceSpec: %v", err)
			}
			if spec.StateDisk != tt.wantState || spec.CacheDisk != tt.wantCache {
				t.Fatalf("StateDisk, CacheDisk = %v, %v, want %v, %v", spec.StateDisk, spec.CacheDisk, tt.wantState, tt.wantCache)
			}
			if tt.wantState {
				if spec.StateDiskSize != 12<<30 {
					t.Errorf("StateDiskSize = %d, want 12 GiB", spec.StateDiskSize)
				}
				st := spec.Guest.State
				if st == nil || st.Agent != oc.Name || !slices.Equal(st.Dirs, tt.wantDirs) || st.Ephemeral != tt.wantEphemeral {
					t.Errorf("Guest.State = %+v, want agent %s dirs %v ephemeral %v", st, oc.Name, tt.wantDirs, tt.wantEphemeral)
				}
			} else if spec.StateDiskSize != 0 || spec.Guest.State != nil {
				t.Errorf("no state disk, got size %d and Guest.State %+v", spec.StateDiskSize, spec.Guest.State)
			}
			if tt.wantCache {
				if spec.CacheDiskSize != 30<<30 || spec.Guest.Cache == nil {
					t.Errorf("CacheDiskSize = %d, Guest.Cache = %+v, want 30 GiB and a cache disk", spec.CacheDiskSize, spec.Guest.Cache)
				}
			} else if spec.CacheDiskSize != 0 || spec.Guest.Cache != nil {
				t.Errorf("no cache disk, got size %d and Guest.Cache %+v", spec.CacheDiskSize, spec.Guest.Cache)
			}
		})
	}

	t.Run("custom agent and alias use the built-in harness", func(t *testing.T) {
		t.Parallel()
		custom, _ := agent.Lookup("claude")
		custom.Name = "claude-opus" // as workspace.Resolve derives a custom agent
		alias, _ := agent.Lookup("opencode")
		for h, want := range map[*agent.Harness]string{&custom: "claude", &alias: "opencode2"} {
			ws := &workspace.Resolved{Name: "test", Agent: *h, CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "10g", CacheDisk: "20g"}
			spec, err := workspaceSpec(t.Context(), ws, vmRuntimeFiles{}, "image", nil, nil, nil)
			if err != nil {
				t.Fatalf("workspaceSpec: %v", err)
			}
			if st := spec.Guest.State; st == nil || st.Agent != want {
				t.Errorf("agent %s: Guest.State = %+v, want agent %s", h.Name, st, want)
			}
		}
	})

	for _, bad := range []workspace.Resolved{
		{Name: "t", CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "1m", CacheDisk: "20g"},
		{Name: "t", CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "10g", CacheDisk: "x"},
	} {
		if _, err := workspaceSpec(t.Context(), &bad, vmRuntimeFiles{}, "image", nil, nil, nil); err == nil {
			t.Errorf("workspaceSpec accepted state_disk %q cache_disk %q", bad.StateDisk, bad.CacheDisk)
		}
	}
}

func TestStatusRestartChangesStateAndCacheDisk(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "ws", Agent: agent.Harness{Name: "opencode"}, CPU: 2, Memory: "4g", StateDisk: "10g", CacheDisk: "20g"}
	running := vm.Spec{Agent: "opencode", CPUs: 2, MemoryMiB: 4096, GuestProtocol: guest.Protocol, Guest: &guest.Config{}, StateDisk: true, CacheDisk: true}
	if got := statusRestartChanges(ws, running); len(got) != 0 {
		t.Fatalf("defaults against a spec without sizes: got %v, want none", got)
	}
	ws.StateDisk, ws.CacheDisk = "20g", "40g"
	if got := statusRestartChanges(ws, running); !slices.Equal(got, []string{"state_disk", "cache_disk"}) {
		t.Fatalf("grown disks: got %v, want [state_disk cache_disk]", got)
	}
	running.StateDisk, running.CacheDisk = false, false
	if got := statusRestartChanges(ws, running); len(got) != 0 {
		t.Fatalf("spec without disks: got %v, want none", got)
	}
}

func TestWorkspaceSpecBuildCA(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "ws", CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "10g", CacheDisk: "20g"}
	ca, err := docker.NewBuildCA([]byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"))
	if err != nil {
		t.Fatalf("NewBuildCA: %v", err)
	}
	tests := []struct {
		name string
		ca   *docker.BuildCA
		want string
	}{
		{name: "no bundle", want: "none"},
		{name: "bundle", ca: ca, want: "sha256:" + ca.Digest()},
	}
	for _, tt := range tests {
		spec, err := workspaceSpec(t.Context(), ws, vmRuntimeFiles{}, "image", nil, nil, tt.ca)
		if err != nil {
			t.Fatalf("%s: workspaceSpec: %v", tt.name, err)
		}
		if spec.BuildCA != tt.want {
			t.Errorf("%s: BuildCA = %q, want %q", tt.name, spec.BuildCA, tt.want)
		}
	}
}

func TestBuildWorkspaceImageCAForwardingFollowsImageStrategy(t *testing.T) {
	t.Parallel()
	ca, err := docker.NewBuildCA([]byte("bundle"))
	if err != nil {
		t.Fatalf("NewBuildCA: %v", err)
	}
	cfg := &config.Config{}
	direct := &workspace.Resolved{Name: "ws", Image: "custom:latest"}
	built := &workspace.Resolved{Name: "ws", EnableDocker: true}
	if buildsImage(cfg, direct) {
		t.Fatal("buildsImage(direct image) = true, want false")
	}
	if !buildsImage(cfg, built) {
		t.Fatal("buildsImage(cascade image) = false, want true")
	}
	for _, tt := range []struct {
		name    string
		ws      *workspace.Resolved
		builder string
		want    bool
		wantErr bool
	}{
		{name: "direct image with docker builder", ws: direct, builder: config.BuilderDocker, want: true},
		{name: "direct image with auto uses host", ws: direct, builder: config.BuilderAuto, want: true},
		{name: "built image with docker builder is rejected", ws: built, builder: config.BuilderDocker, wantErr: true},
		{name: "built image with auto uses builder vm", ws: built, builder: config.BuilderAuto},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			forwardCA := buildsImage(cfg, tt.ws) && ca != nil
			got, _, err := useHostDocker(tt.builder, tt.ws.IsolatedBuild, forwardCA, nil)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("useHostDocker = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestBuilderPullError(t *testing.T) {
	t.Parallel()
	pull := errors.Join(docker.ErrImagePull, errors.New("dial tcp 10.0.0.1:443: connect: connection refused"))
	log := filepath.Join("state", "builder", "broker.jsonl")

	tests := []struct {
		name     string
		label    string
		isolated bool
		want     []string
		unwanted []string
	}{
		{
			name:  "shared builder",
			label: "shared image builder VM",
			want: []string{
				"connection refused", "shared image builder VM", log, "does not apply workspace network rules",
				"If the registry is on a private network", "isolated_build = true", "internal_zones", "host Docker daemon",
			},
			unwanted: []string{"ca_bundle"},
		},
		{
			name:     "isolated builder",
			label:    "image builder VM for workspace demo",
			isolated: true,
			want:     []string{"connection refused", "image builder VM for workspace demo", log, "host Docker daemon"},
			unwanted: []string{"ca_bundle", "isolated_build", "workspace network rules"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := builderPullError(pull, tt.label, tt.isolated, log)
			if !errors.Is(err, docker.ErrImagePull) {
				t.Errorf("error %q lost ErrImagePull", err)
			}
			if !strings.HasPrefix(err.Error(), pull.Error()+"\n") {
				t.Errorf("error %q does not start with the original error", err)
			}
			for _, want := range tt.want {
				assertContains(t, err.Error(), want)
			}
			for _, bad := range tt.unwanted {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("error %q has %q", err, bad)
				}
			}
		})
	}
}

func TestWorkspaceSpecDesktop(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		desktop     bool
		proxy       []workspace.ProxyRoute
		wantDesktop bool
		wantPorts   []uint16
	}{
		{name: "neither"},
		{
			name:      "proxy only",
			proxy:     []workspace.ProxyRoute{{Name: "api", Port: 8080}, {Name: "app", Port: 3000}},
			wantPorts: []uint16{3000, 8080},
		},
		{
			name:        "desktop only",
			desktop:     true,
			proxy:       []workspace.ProxyRoute{{Name: config.DesktopRouteName, Port: config.DesktopWebPort}},
			wantDesktop: true,
			wantPorts:   []uint16{6080},
		},
		{
			name:        "desktop and proxy with a shared port",
			desktop:     true,
			proxy:       []workspace.ProxyRoute{{Name: "a", Port: 3000}, {Name: "b", Port: 3000}, {Name: config.DesktopRouteName, Port: config.DesktopWebPort}},
			wantDesktop: true,
			wantPorts:   []uint16{3000, 6080},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ws := &workspace.Resolved{Name: "test", CPU: 2, Memory: "2G", DockerDisk: "20g", StateDisk: "10g", CacheDisk: "20g", Desktop: workspace.Desktop{Enable: tt.desktop}, Proxy: tt.proxy}
			spec, err := workspaceSpec(t.Context(), ws, vmRuntimeFiles{}, "image", nil, nil, nil)
			if err != nil {
				t.Fatalf("workspaceSpec: %v", err)
			}
			if got := spec.Guest.Desktop != nil; got != tt.wantDesktop {
				t.Errorf("Guest.Desktop set = %v, want %v", got, tt.wantDesktop)
			}
			if spec.Guest.ProxyRelay == nil || !slices.Equal(spec.Guest.ProxyRelay.Ports, tt.wantPorts) {
				t.Errorf("Guest.ProxyRelay = %+v, want ports %v", spec.Guest.ProxyRelay, tt.wantPorts)
			}
			for _, e := range spec.Guest.Env {
				if strings.HasPrefix(e, "DISPLAY=") {
					t.Errorf("host-side session env sets %q; the guest adds DISPLAY itself", e)
				}
			}
		})
	}
}

// benignProcess starts a sleeping child that holds extra open, and stops it
// when the test ends.
func benignProcess(t *testing.T, extra ...*os.File) int {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	cmd.ExtraFiles = extra
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// fakeRunner records an active VM runner with pid in stateDir, as an orphaned
// runner whose supervisor is gone.
func fakeRunner(t *testing.T, stateDir string, pid int) {
	t.Helper()
	dir := filepath.Join(stateDir, "microvm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rec := []byte(`{"version":1,"active":true,"pid":` + strconv.Itoa(pid) + `}`)
	if err := os.WriteFile(filepath.Join(dir, "go-microvm-state.json"), rec, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeDetachedStart holds the start lock of stateDir in a child that outlives
// the descriptor of this process, as a detached builder between its spawn and
// its first state write does.
func fakeDetachedStart(t *testing.T, stateDir, name string) {
	t.Helper()
	lock, err := holdStartLock(stateDir, name)
	if err != nil {
		t.Fatal(err)
	}
	benignProcess(t, lock)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDownVMPurgeRefusesLiveBuilder(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, stateDir string)
		wantErr string
	}{
		{
			name: "builder start in flight",
			setup: func(t *testing.T, stateDir string) {
				fakeDetachedStart(t, filepath.Join(stateDir, "builder"), "builder")
			},
			wantErr: `isolated builder of workspace "app" is being started`,
		},
		{
			name: "orphaned builder runner",
			setup: func(t *testing.T, stateDir string) {
				fakeRunner(t, filepath.Join(stateDir, "builder"), benignProcess(t))
			},
			wantErr: `isolated builder VM of workspace "app" still runs`,
		},
		{
			name: "orphaned workspace runner",
			setup: func(t *testing.T, stateDir string) {
				fakeRunner(t, stateDir, benignProcess(t))
			},
			wantErr: `the VM of workspace "app" still runs`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ws := &workspace.Resolved{Name: "app"}
			stateDir := vmStateDir(ws.Name)
			keep := filepath.Join(stateDir, "home", "keep")
			if err := os.MkdirAll(filepath.Dir(keep), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keep, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			tt.setup(t, stateDir)

			err := downVM(context.Background(), ws, true)
			if err == nil {
				t.Fatal("downVM(purge) with a live builder or runner = nil, want it refused")
			}
			assertContains(t, err.Error(), tt.wantErr)
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("refused purge deleted the state: %v", err)
			}
		})
	}
}

func TestStatusRestartChangesDesktop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	base := vm.Spec{Agent: "opencode", CPUs: 2, MemoryMiB: 4096, GuestProtocol: guest.Protocol}
	ws := &workspace.Resolved{Name: "ws", Agent: agent.Harness{Name: "opencode"}, CPU: 2, Memory: "4g"}
	desktopRoute := []workspace.ProxyRoute{{Name: config.DesktopRouteName, Port: config.DesktopWebPort}}
	runningDesktop := guest.Config{Desktop: &guest.Desktop{}, ProxyRelay: &guest.ProxyRelay{Ports: []uint16{6080}}}
	tests := []struct {
		name    string
		desktop bool
		proxy   []workspace.ProxyRoute
		running guest.Config
		// wantLive is what a guest that replaces its relay allowlist needs a
		// restart for: the desktop only. wantOld is the same for a guest that
		// cannot, which also needs the proxy routes restarted.
		wantLive []string
		wantOld  []string
	}{
		{name: "none"},
		{name: "desktop enabled", desktop: true, proxy: desktopRoute, wantLive: []string{"desktop.enable"}, wantOld: []string{"desktop.enable"}},
		{name: "desktop disabled", running: runningDesktop, wantLive: []string{"desktop.enable"}, wantOld: []string{"desktop.enable"}},
		{name: "desktop unchanged", desktop: true, proxy: desktopRoute, running: runningDesktop},
		{
			name: "desktop enabled beside a route", desktop: true,
			proxy:    []workspace.ProxyRoute{{Name: "app", Port: 3000}, desktopRoute[0]},
			running:  guest.Config{ProxyRelay: &guest.ProxyRelay{Ports: []uint16{3000}}},
			wantLive: []string{"desktop.enable"}, wantOld: []string{"desktop.enable"},
		},
	}
	for _, tt := range tests {
		w := *ws
		w.Desktop.Enable, w.Proxy = tt.desktop, tt.proxy
		running := base
		g := tt.running
		running.Guest = &g
		if got := statusRestartChanges(&w, running); !slices.Equal(got, tt.wantLive) {
			t.Errorf("%s: live proxy guest: got %v, want %v", tt.name, got, tt.wantLive)
		}
		old := running
		old.GuestProtocol = liveProxyGuestProtocol - 1
		wantOld := append(slices.Clone(tt.wantOld), "the upgraded jailoc guest")
		if got := statusRestartChanges(&w, old); !slices.Equal(got, wantOld) {
			t.Errorf("%s: old guest: got %v, want %v", tt.name, got, wantOld)
		}
	}
}

func TestMissingDesktopFiles(t *testing.T) {
	t.Parallel()
	all := func(...string) (bool, error) { return true, nil }
	got, err := missingDesktopFiles(true, all)
	if err != nil || len(got) != 0 {
		t.Fatalf("complete image: got %v, %v; want none", got, err)
	}
	var asked [][]string
	none := func(paths ...string) (bool, error) {
		asked = append(asked, paths)
		return false, nil
	}
	got, err = missingDesktopFiles(false, none)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Xvfb", "openbox", "dbus-run-session", "xterm", "selkies"}
	if !slices.Equal(got, want) {
		t.Errorf("empty image: missing %v, want %v", got, want)
	}
	if len(asked) != len(want) {
		t.Errorf("asked for %d files, want %d", len(asked), len(want))
	}
	onlySelkies := func(paths ...string) (bool, error) {
		return slices.Contains(paths, "usr/bin/selkies"), nil
	}
	if got, _ := missingDesktopFiles(false, onlySelkies); !slices.Equal(got, want[:4]) {
		t.Errorf("image with only selkies: missing %v, want %v", got, want[:4])
	}
	noChrome := func(paths ...string) (bool, error) {
		return !slices.Contains(paths, "opt/google/chrome/google-chrome"), nil
	}
	if got, _ := missingDesktopFiles(false, noChrome); len(got) != 0 {
		t.Errorf("desktop without chrome: missing %v, want none", got)
	}
	if got, _ := missingDesktopFiles(true, noChrome); !slices.Equal(got, []string{"google-chrome"}) {
		t.Errorf("desktop with chrome: missing %v, want google-chrome", got)
	}
	wantErr := errors.New("read layer")
	if _, err := missingDesktopFiles(false, func(...string) (bool, error) { return false, wantErr }); !errors.Is(err, wantErr) {
		t.Errorf("lookup error: got %v, want it wrapped", err)
	}
}

func TestDesktopImageError(t *testing.T) {
	t.Parallel()
	err := desktopImageError("ws", []string{"Xvfb", "selkies"})
	if err == nil {
		t.Fatal("no error for missing files")
	}
	for _, want := range []string{`workspace "ws"`, "desktop.enable", "Xvfb, selkies", "xvfb", "dbus-x11", "xterm", "selkies-project/selkies/releases", "desktop.enable = false"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if err := desktopImageError("ws", nil); err != nil {
		t.Errorf("nothing missing: got %v", err)
	}
	chromeOnly := desktopImageError("ws", []string{"google-chrome"})
	for _, want := range []string{"desktop.chrome is on", "/opt/google/chrome/google-chrome", "google-chrome-stable", "desktop.chrome = false"} {
		if chromeOnly == nil || !strings.Contains(chromeOnly.Error(), want) {
			t.Errorf("chrome error %v lacks %q", chromeOnly, want)
		}
	}
	both := desktopImageError("ws", []string{"Xvfb", "google-chrome"})
	for _, want := range []string{"desktop.enable is on", "Xvfb, google-chrome", "google-chrome-stable", "desktop.enable = false"} {
		if both == nil || !strings.Contains(both.Error(), want) {
			t.Errorf("desktop and chrome error %v lacks %q", both, want)
		}
	}
}

func TestConfigureVMDesktopOff(t *testing.T) {
	t.Parallel()
	spec := vm.Spec{Guest: &guest.Config{}}
	if err := configureVMDesktop(&workspace.Resolved{Name: "ws"}, &spec); err != nil {
		t.Fatalf("desktop off: %v", err)
	}
}

func TestDownVMPurgeDeletesWhenBuilderGone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "app"}
	stateDir := vmStateDir(ws.Name)
	builderDir := filepath.Join(stateDir, "builder")
	// A finished start leaves its lock file and a stopped runner's record.
	lock, err := holdStartLock(builderDir, "builder")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	pid := benignProcess(t)
	fakeRunner(t, builderDir, pid)
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	_ = proc.Kill()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if alive, err := vmAlive(builderDir); err != nil {
			t.Fatal(err)
		} else if !alive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("benign runner still counts as alive after it was killed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := downVM(context.Background(), ws, true); err != nil {
		t.Fatalf("downVM(purge) with no live builder or runner = %v, want nil", err)
	}
	if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state directory after purge: %v, want it deleted", err)
	}
}

func TestDownVMPurgeDeletesWorkspaceHostFiles(t *testing.T) {
	tests := []struct {
		name string
		// configDir returns the directory of the active configuration file
		// for the temporary home.
		configDir func(t *testing.T, home string) string
	}{
		{
			name: "default config dir",
			configDir: func(_ *testing.T, home string) string {
				return filepath.Join(home, ".config", "jailoc")
			},
		},
		{
			name: "custom config file",
			configDir: func(t *testing.T, home string) string {
				dir := filepath.Join(home, "elsewhere")
				t.Setenv(config.PathEnv, filepath.Join(dir, "jailoc.toml"))
				return dir
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			configDir := tc.configDir(t, home)
			ws := &workspace.Resolved{Name: "app"}

			write := func(path string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stateDir := vmStateDir(ws.Name)
			purged := []string{
				filepath.Join(stateDir, "state.img"),
				filepath.Join(workspaceCacheDir(ws.Name), "tui-container.json"),
				filepath.Join(workspaceCacheDir(ws.Name), "tui-plugin", "index.js"),
				filepath.Join(configDir, "workspaces", ws.Name, caBundleFilename),
			}
			kept := []string{
				vmStateDir(ws.Name) + ".secret-cache.lock",
				vmStateDir(ws.Name) + ".secret-cache.gen",
				filepath.Join(configDir, "jailoc.toml"),
				filepath.Join(configDir, "config.toml"),
				filepath.Join(configDir, "workspaces", "other", caBundleFilename),
				filepath.Join(workspaceCacheDir("other"), "tui-container.json"),
				filepath.Join(vmStateDir("other"), "state.img"),
				filepath.Join(jailocCacheDir(), "jailoc.log"),
			}
			for _, p := range slices.Concat(purged, kept) {
				write(p)
			}
			if err := os.WriteFile(vmStateDir(ws.Name)+".secret-cache.gen", []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
			genBefore, err := secretCacheGeneration(ws.Name)
			if err != nil {
				t.Fatal(err)
			}
			// A read-only directory, as the guest data tree can leave.
			if err := os.Chmod(filepath.Join(workspaceCacheDir(ws.Name), "tui-plugin"), 0o500); err != nil { //nolint:gosec // G302: read-only directory, the purge must still delete it
				t.Fatal(err)
			}

			if err := downVM(context.Background(), ws, true); err != nil {
				t.Fatalf("downVM(purge) = %v, want nil", err)
			}
			for _, p := range purged {
				if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s after purge: %v, want it deleted", p, err)
				}
			}
			for _, dir := range []string{stateDir, workspaceCacheDir(ws.Name), filepath.Join(configDir, "workspaces", ws.Name)} {
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s after purge: %v, want it deleted", dir, err)
				}
			}
			for _, p := range kept {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("%s after purge: %v, want it kept", p, err)
				}
			}
			// The generation file survives, so a command started before the
			// purge still sees an older generation.
			genAfter, err := secretCacheGeneration(ws.Name)
			if err != nil {
				t.Fatal(err)
			}
			if genAfter <= genBefore {
				t.Errorf("secret cache generation after purge = %d, want more than %d", genAfter, genBefore)
			}
		})
	}
}

func TestRunUpVMWritesNoHostFilesWithoutStartLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := &workspace.Resolved{Name: "app"}
	lock, err := holdStartLock(vmStateDir(ws.Name), ws.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()

	err = runUpVM(context.Background(), &config.Config{}, ws)
	if err == nil {
		t.Fatal("runUpVM() while another process holds the start lock = nil error, want it refused")
	}
	assertContains(t, err.Error(), "being started by another jailoc process")
	// A purge deletes these directories under the same lock, so a start
	// that has not taken it must not have written them.
	for _, dir := range []string{workspaceCacheDir(ws.Name), filepath.Join(config.ConfigDir(), "workspaces", ws.Name)} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s after a refused start: %v, want it absent", dir, err)
		}
	}
}
