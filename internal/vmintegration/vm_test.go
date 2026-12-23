//go:build vmintegration

// Package vmintegration boots real workspace VMs with jailoc and checks them
// from the host and from inside the guest. It needs /dev/kvm (Linux) or the
// Hypervisor framework (macOS), a go-microvm runner built from the revision
// pinned in go.mod, and a host Docker daemon for image builds:
//
//	JAILOC_VM_RUNNER=/path/to/go-microvm-runner JAILOC_VM_LIBDIR=/path/to/libs \
//	  go test -tags vmintegration -v -timeout 45m ./internal/vmintegration/
package vmintegration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh/agent"

	"github.com/seznam/jailoc/internal/vm"
)

const (
	workspaceName = "vmtest"
	hostPort      = "18080"
	agentComment  = "jailoc-vmintegration"
)

var (
	binaryPath string
	home       string
	project    string
)

func TestMain(m *testing.M) {
	maybeRunSeatbeltShim()
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if os.Getenv("JAILOC_VM_RUNNER") == "" {
		fmt.Fprintln(os.Stderr, "JAILOC_VM_RUNNER is not set; skipping VM integration tests")
		return 0
	}
	root, err := projectRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	tmp, err := os.MkdirTemp("", "jailoc-vmintegration-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	binaryPath = filepath.Join(tmp, "jailoc")
	if err := buildTestBinary(root, tmp, binaryPath); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// Workspace paths may not live under /tmp, so the test home is created
	// in the real home directory.
	realHome, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	home, err = os.MkdirTemp(realHome, "jailoc-vm-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(home) }()
	project = filepath.Join(home, "project")
	return m.Run()
}

// buildTestBinary compiles a vmintegration-tagged jailoc-guest into the embed
// path, builds jailoc with it, and always restores (or removes) the original
// embedded guest binary so plain local builds never pick up the test guest.
func buildTestBinary(root, tmp, outPath string) (retErr error) {
	guestRel := filepath.Join("internal", "guestbin", "bin", runtime.GOARCH, "jailoc-guest")
	guestAbs := filepath.Join(root, guestRel)

	var origData []byte
	var origPerm os.FileMode
	hadOrig := false
	if info, err := os.Stat(guestAbs); err == nil {
		data, readErr := os.ReadFile(guestAbs) //nolint:gosec // G304: fixed repo path
		if readErr != nil {
			return fmt.Errorf("backup existing guest binary: %w", readErr)
		}
		origData = data
		origPerm = info.Mode().Perm()
		hadOrig = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat existing guest binary: %w", err)
	}
	defer func() {
		if hadOrig {
			if err := os.WriteFile(guestAbs, origData, origPerm); err != nil { //nolint:gosec // G306: restores original binary permissions
				retErr = errors.Join(retErr, fmt.Errorf("restore guest binary: %w", err))
			}
			return
		}
		if err := os.Remove(guestAbs); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, fmt.Errorf("remove test guest binary: %w", err))
		}
	}()

	_ = tmp
	builds := []struct {
		args []string
		env  []string
	}{
		{
			// Build jailoc-guest for the host arch with vmintegration so the
			// /tmp TTL cleaner uses a short sweep interval instead of 15 minutes.
			args: []string{"build", "-tags", "vmintegration", "-trimpath", "-buildvcs=false", "-ldflags", "-s -w", "-o", guestRel, "./cmd/jailoc-guest"},
			env:  []string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=" + runtime.GOARCH},
		},
		{
			// The vmintegration tag adds the probe that runs in the runner's Landlock domain.
			args: []string{"build", "-tags", "vmintegration", "-o", outPath, "./cmd/jailoc"},
			env:  []string{"CGO_ENABLED=0"},
		},
	}
	for _, b := range builds {
		cmd := exec.Command("go", b.args...) //nolint:gosec // G204: fixed go subcommands
		cmd.Dir = root
		cmd.Env = append(os.Environ(), b.env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("go %s: %w\n%s", strings.Join(b.args, " "), err, out)
		}
	}
	return nil
}

func projectRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found")
		}
		dir = parent
	}
}

// writeConfig writes the test configuration with IPv6 on; extra is
// appended to the workspace table.
func writeConfig(t *testing.T, extra string) {
	t.Helper()
	writeNetworkConfig(t, extra, true)
}

// writeNetworkConfig writes the test configuration; extra is appended to the
// workspace table.
func writeNetworkConfig(t *testing.T, extra string, ipv6 bool) {
	t.Helper()
	cfg := fmt.Sprintf(`[vm]
runner = %q
lib_dir = %q

[workspaces.%s]
backend = "vm"
paths = [%q]
cpu = 2.0
memory = "3g"
ports = ["%s:8080"]
ssh_auth_sock = true
enable_docker = true
%s

[workspaces.%[7]s.network]
ipv6 = %[8]t
dns = "1.1.1.1"

# Docker Hub serves image blobs from Cloudflare or, at times, from S3.
[[workspaces.%[7]s.network.rules]]
name = "dev-deps"
allow = ["example.com", "*.nip.io", "*.docker.io", "*.docker.com", "docker-images-prod.s3.dualstack.us-east-1.amazonaws.com", "dl-cdn.alpinelinux.org"]

[[workspaces.%[7]s.network.rules]]
name = "blocked"
deny = ["example.org", "*.example.org"]
[workspaces.%[7]s.secrets.env.VMTEST_TOKEN]
from_env = "VMTEST_HOST_TOKEN"

[workspaces.%[7]s.secrets.env.VMTEST_CMD]
from_command = "echo cmd-token"

[workspaces.%[7]s.secrets.file.vmtest-file]
from_command = "printf 'line1\\nline2'"
`, os.Getenv("JAILOC_VM_RUNNER"), os.Getenv("JAILOC_VM_LIBDIR"), workspaceName, project, hostPort, extra, workspaceName, ipv6)
	dir := filepath.Join(home, ".config", "jailoc")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil { //nolint:gosec // G703: test directory
		t.Fatal(err)
	}
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "README.txt"), []byte("hello from host\n"), 0o600); err != nil { //nolint:gosec // G703: test directory
		t.Fatal(err)
	}
}

// startAgent serves an in-memory SSH agent with one generated key.
func startAgent(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: key, Comment: agentComment}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(home, "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_ = agent.ServeAgent(keyring, c)
			}()
		}
	}()
	return sock
}

func jailoc(ctx context.Context, t *testing.T, agentSock string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, binaryPath, args...) //nolint:gosec // G204: the jailoc binary under test
	cmd.Dir = project
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"SSH_AUTH_SOCK="+agentSock,
		"VMTEST_HOST_TOKEN=token-from-host",
		"OPENCODE_SERVER_PASSWORD=vmintegration",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("jailoc %s: %v\n%s", strings.Join(args, " "), err, tail(out, 6000))
	}
	return string(out)
}

func tail(b []byte, n int) []byte {
	if len(b) > n {
		return b[len(b)-n:]
	}
	return b
}

func stateDir() string {
	return filepath.Join(home, ".cache", "jailoc-vm", "workspaces", workspaceName)
}

// guest runs a shell command in the workspace VM as the agent user.
func guest(ctx context.Context, t *testing.T, command string) (string, error) {
	t.Helper()
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	client, err := vm.DialSSH(cctx, stateDir())
	if err != nil {
		t.Fatalf("dial workspace VM: %v", err)
	}
	defer func() { _ = client.Close() }()
	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("ssh session: %v", err)
	}
	defer func() { _ = sess.Close() }()
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := sess.CombinedOutput(command)
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		return string(r.out), r.err
	case <-cctx.Done():
		return "", fmt.Errorf("command %q timed out", command)
	}
}

func mustGuest(ctx context.Context, t *testing.T, command string) string {
	t.Helper()
	out, err := guest(ctx, t, command)
	if err != nil {
		t.Fatalf("guest %q: %v\n%s", command, err, out)
	}
	return strings.TrimSpace(out)
}

func dumpLogs(t *testing.T) {
	t.Helper()
	for _, name := range []string{"supervisor.log", "microvm/vm.log", "microvm/console.log", "broker.jsonl"} {
		data, err := os.ReadFile(filepath.Join(stateDir(), name)) //nolint:gosec // G304: test state file
		if err != nil {
			continue
		}
		t.Logf("==== %s ====\n%s", name, tail(data, 8000))
	}
}

func TestWorkspaceVM(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	snapshot := filepath.Join(home, "snapshot.txt")
	if err := os.WriteFile(snapshot, []byte("first\n"), 0o600); err != nil { //nolint:gosec // G703: test directory
		t.Fatal(err)
	}
	writeConfig(t, fmt.Sprintf(`snapshots = ["%s:/home/agent/.vmtest-snapshot"]`, snapshot))
	agentSock := startAgent(t)
	t.Cleanup(func() {
		if t.Failed() {
			dumpLogs(t)
		}
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer ccancel()
		cmd := exec.CommandContext(cctx, binaryPath, "down", "--purge", workspaceName)
		cmd.Env = append(os.Environ(), "HOME="+home)
		_ = cmd.Run()
	})

	probes := runnerProbes(agentSock, snapshot)
	_, noPython := exec.LookPath("python3")
	if runtime.GOOS == "linux" && noPython == nil {
		t.Setenv(runnerProbeEnv, runnerProbeScript(probes))
	}

	start := time.Now()
	jailoc(ctx, t, agentSock, "up", workspaceName)
	t.Logf("first up: %s", time.Since(start).Round(time.Second))

	t.Run("agent user and sudo", func(t *testing.T) {
		if got := mustGuest(ctx, t, "id -u"); got != "1000" {
			t.Fatalf("id -u = %q, want 1000", got)
		}
		if got := mustGuest(ctx, t, "sudo -n id -u"); got != "0" {
			t.Fatalf("sudo id -u = %q", got)
		}
		if got := mustGuest(ctx, t, "stat -c %u:%g /etc/passwd ~ "+project); got != "0:0\n1000:1000\n1000:1000" {
			t.Fatalf("guest ownership = %q, want root files, agent home and project", got)
		}
	})

	t.Run("runtime is Ubuntu 26.04 with Python 3.14", func(t *testing.T) {
		const want = "ubuntu 26.04\n3.14"
		got := mustGuest(ctx, t, `. /etc/os-release; echo "$ID $VERSION_ID"; python3 -c 'import sys; print("%d.%d" % sys.version_info[:2])'`)
		if got != want {
			t.Fatalf("guest OS and Python = %q, want %q", got, want)
		}
	})

	t.Run("root filesystem from EROFS layers keeps image ownership", func(t *testing.T) {
		// The layers keep the image's own IDs: /etc/shadow belongs to the
		// shadow group and sudo stays setuid root. /usr/bin/sudo may be an
		// alternatives symlink, so stat follows it to the real binary.
		if got := mustGuest(ctx, t, "findmnt -n -o FSTYPE /; stat -c %u:%g /etc/shadow; stat -L -c %u:%a /usr/bin/sudo"); got != "overlay\n0:42\n0:4755" {
			t.Fatalf("root filesystem = %q, want an overlay with the image's owners and modes", got)
		}
	})

	t.Run("guest clock follows the host", func(t *testing.T) {
		// Set the clock back like a host sleep does; jailoc-guest steps it
		// back to host time on its next sync.
		mustGuest(ctx, t, "sudo -n date -s @1000000000 >/dev/null")
		deadline := time.Now().Add(2 * time.Minute)
		for {
			got, err := strconv.ParseInt(mustGuest(ctx, t, "date +%s"), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			skew := time.Duration(got-time.Now().Unix()) * time.Second
			if skew.Abs() <= 2*time.Second {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("guest clock is %s off the host", skew)
			}
			time.Sleep(5 * time.Second)
		}
	})

	t.Run("runner confined on Linux", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Landlock confinement of the runner is Linux-only")
		}
		want, err := filepath.EvalSymlinks(os.Getenv("JAILOC_VM_RUNNER"))
		if err != nil {
			t.Fatal(err)
		}
		exes, _ := filepath.Glob("/proc/[0-9]*/exe")
		found := false
		for _, exe := range exes {
			if target, err := os.Readlink(exe); err != nil || target != want {
				continue
			}
			status, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "status")) //nolint:gosec // G304: procfs
			if err != nil {
				continue
			}
			found = true
			// jailoc sets no_new_privs right before it applies the Landlock domain.
			if !strings.Contains(string(status), "NoNewPrivs:\t1") {
				t.Fatalf("runner %s was started without the Landlock confinement", filepath.Dir(exe))
			}
		}
		if !found {
			t.Fatal("no running go-microvm-runner process found")
		}
	})

	t.Run("confined runner stays inside its rules", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Landlock confinement of the runner is Linux-only")
		}
		if noPython != nil {
			t.Skip("the runner probe needs python3 on the host")
		}
		checkRunnerProbe(t, probes)
	})

	t.Run("project share", func(t *testing.T) {
		if got := mustGuest(ctx, t, "cat "+filepath.Join(project, "README.txt")); got != "hello from host" {
			t.Fatalf("README = %q", got)
		}
		mustGuest(ctx, t, "echo from-guest > "+filepath.Join(project, "guest.txt"))
		data, err := os.ReadFile(filepath.Join(project, "guest.txt")) //nolint:gosec // G304: test file
		if err != nil || strings.TrimSpace(string(data)) != "from-guest" {
			t.Fatalf("guest file on host = %q, %v", data, err)
		}
		// Files the agent creates belong to the host user.
		if info, err := os.Stat(filepath.Join(project, "guest.txt")); err != nil {
			t.Fatal(err)
		} else if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
			t.Fatalf("guest file owner on host = %d, want %d", st.Uid, os.Getuid())
		}
	})

	t.Run("secrets", func(t *testing.T) {
		got := mustGuest(ctx, t, `/.jailoc/jailoc-guest run -- sh -c 'echo "$VMTEST_TOKEN $VMTEST_CMD"; ls /run/secrets; cat /run/secrets/vmtest-file'`)
		if got != "token-from-host cmd-token\nvmtest-file\nline1\nline2" {
			t.Fatalf("secrets = %q", got)
		}
	})

	t.Run("network policy", func(t *testing.T) {
		if got := mustGuest(ctx, t, "curl -sS -m 20 -4 -o /dev/null -w '%{http_code}' https://example.com"); got != "200" {
			t.Fatalf("public https = %q", got)
		}
		for _, target := range []string{"http://10.0.0.1/", "http://192.168.127.1:22/", "http://169.254.169.254/"} {
			if out, err := guest(ctx, t, "curl -sS -m 5 -o /dev/null "+target); err == nil {
				t.Fatalf("%s reachable from the guest: %s", target, out)
			}
		}
	})

	t.Run("traffic, strace and exec", func(t *testing.T) {
		traffic := jailoc(ctx, t, agentSock, "traffic", "-n", "-1", "--json")
		for _, want := range []string{`"event":"l7"`, `"sni":"example.com"`, `"reason":"denied-range"`} {
			if !strings.Contains(traffic, want) {
				t.Fatalf("traffic log misses %s:\n%s", want, tail([]byte(traffic), 4000))
			}
		}
		if procs := jailoc(ctx, t, agentSock, "strace", "-n", "-1"); !strings.Contains(procs, "curl -sS -m 20") {
			t.Fatalf("strace misses the curl command:\n%s", tail([]byte(procs), 4000))
		}
		if got := strings.TrimSpace(jailoc(ctx, t, agentSock, "exec", "--", "sh", "-c", "id -un; pwd")); got != "agent\n"+project {
			t.Fatalf("exec output = %q", got)
		}
		cmd := exec.CommandContext(ctx, binaryPath, "exec", "--", "sh", "-c", "exit 5") //nolint:gosec // G204: the jailoc binary under test
		cmd.Dir = project
		cmd.Env = append(os.Environ(), "HOME="+home)
		var exitErr *exec.ExitError
		if err := cmd.Run(); !errors.As(err, &exitErr) || exitErr.ExitCode() != 5 {
			t.Fatalf("exec exit status = %v, want 5", err)
		}
	})

	t.Run("filtered DNS", func(t *testing.T) {
		if out, err := guest(ctx, t, "getent hosts example.org"); err == nil {
			t.Fatalf("blocked zone resolved: %s", out)
		}
		mustGuest(ctx, t, "getent hosts example.com")
	})

	t.Run("IPv6 configuration and policy", func(t *testing.T) {
		// The image has no iproute2; read the kernel tables directly.
		mustGuest(ctx, t, "grep -E '^fd000127000000000000000000000002 [0-9a-f]+ 40 .*eth0$' /proc/net/if_inet6")
		mustGuest(ctx, t, "grep -E '^0{32} 00 0{32} 00 fe800000000000000000000000000001 .*eth0$' /proc/net/ipv6_route")
		mustGuest(ctx, t, `python3 - <<'PY'
import errno
import socket
for target in ["fd42::1", "fd00:127::1", "fd00:ec2::254", "2001:db8::1"]:
    with socket.socket(socket.AF_INET6, socket.SOCK_STREAM) as conn:
        conn.settimeout(3)
        result = conn.connect_ex((target, 443))
        assert result == errno.ECONNREFUSED, (target, result)
print("ipv6-policy-ok")
PY`)
		mustGuest(ctx, t, `python3 - <<'PY'
import socket
assert socket.getaddrinfo("example.com", 443, socket.AF_INET6)
try:
    socket.getaddrinfo("example.org", 443, socket.AF_INET6)
except socket.gaierror:
    pass
else:
    raise AssertionError("blocked AAAA resolved")
print("ipv6-dns-ok")
PY`)
	})

	t.Run("negative egress", func(t *testing.T) {
		checkNegativeEgress(ctx, t, agentSock)
	})

	t.Run("no host vsock", func(t *testing.T) {
		checkNoVsock(ctx, t)
	})

	t.Run("memory: zram swap and reclaim", func(t *testing.T) {
		// The reclaim loop writes the root cgroup's memory.reclaim.
		mustGuest(ctx, t, "echo 1M swappiness=0 | sudo -n tee /sys/fs/cgroup/memory.reclaim")
		if got := mustGuest(ctx, t, "cat /proc/swaps"); !strings.Contains(got, "/dev/zram0") {
			t.Fatalf("/proc/swaps = %q", got)
		}
		if got := mustGuest(ctx, t, "cat /proc/sys/vm/swappiness"); got != "100" {
			t.Fatalf("swappiness = %q", got)
		}
	})

	t.Run("OOM scores of a session", func(t *testing.T) {
		// The session program records its PID and that of a child it starts;
		// the session holder is its parent.
		mustGuest(ctx, t, `/.jailoc/jailoc-guest session open --new -C /tmp -- sh -c 'sleep 600 & echo $$ $! > /tmp/oom-pids; wait' </dev/null >/dev/null 2>&1`)
		got := mustGuest(ctx, t, `for i in $(seq 1 50); do test -s /tmp/oom-pids && break; sleep 0.1; done; sleep 0.5
read agent child < /tmp/oom-pids
holder=$(sed -n 's/^PPid:[[:space:]]*//p' /proc/$agent/status)
cat /proc/$holder/oom_score_adj /proc/$agent/oom_score_adj /proc/$child/oom_score_adj
# The agent shell exits once its wait returns, so only the child is killed.
kill "$child"`)
		if got != "-1000\n-500\n0" {
			t.Fatalf("oom_score_adj of holder, agent, child = %q, want -1000, -500, 0", got)
		}
	})

	t.Run("OOM kill spares the agent", func(t *testing.T) {
		// The session program holds 60% of RAM, then starts a child that
		// allocates until the kernel OOM killer steps in. Random bytes defeat
		// zram compression. The child must be the victim, not the agent.
		mustGuest(ctx, t, `cat > /tmp/oom-agent.py <<'PY'
import os, subprocess, sys
total = int(open("/proc/meminfo").readline().split()[1]) * 1024
held = [os.urandom(16 << 20) for _ in range(total * 6 // 10 // (16 << 20))]
hog = "import os\nb = []\nwhile True: b.append(os.urandom(16 << 20))"
child = subprocess.Popen([sys.executable, "-c", hog])
open("/tmp/oom-child", "w").write(str(child.pid))
code = child.wait()
open("/tmp/oom-result.tmp", "w").write(str(code))
os.rename("/tmp/oom-result.tmp", "/tmp/oom-result")
PY
/.jailoc/jailoc-guest session open --new -C /tmp -- python3 /tmp/oom-agent.py </dev/null >/dev/null 2>&1`)
		got := mustGuest(ctx, t, `for i in $(seq 1 1200); do test -s /tmp/oom-result && break; sleep 0.1; done
echo "$(cat /tmp/oom-result)"
sudo -n dmesg | grep -q "Killed process $(cat /tmp/oom-child) " && echo child-killed`)
		if got != "-9\nchild-killed" {
			t.Fatalf("OOM result = %q, want the child killed (-9) and the agent alive to report it", got)
		}
	})

	t.Run("SSH agent", func(t *testing.T) {
		if got := mustGuest(ctx, t, "/.jailoc/jailoc-guest run -- ssh-add -l"); !strings.Contains(got, agentComment) {
			t.Fatalf("ssh-add -l = %q", got)
		}
	})

	t.Run("GPG agent forwarding, reload and revocation", func(t *testing.T) {
		gnupgHome := filepath.Join(home, ".gnupg")
		if err := os.MkdirAll(gnupgHome, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GNUPGHOME", gnupgHome)
		gpgCmd := exec.CommandContext(ctx, "gpg", "--batch", "--passphrase", "", "--quick-generate-key", "VM Test <vmtest@example.com>", "ed25519", "sign", "never")
		gpgCmd.Env = append(os.Environ(), "HOME="+home, "GNUPGHOME="+gnupgHome)
		if out, err := gpgCmd.CombinedOutput(); err != nil {
			t.Fatalf("gpg --quick-generate-key: %v\n%s", err, out)
		}
		t.Cleanup(func() {
			kill := exec.Command("gpgconf", "--kill", "gpg-agent")
			kill.Env = append(os.Environ(), "HOME="+home, "GNUPGHOME="+gnupgHome)
			_ = kill.Run()
		})
		writeConfig(t, fmt.Sprintf("gpg_agent = true\nsnapshots = [%q]", snapshot+":/home/agent/.vmtest-snapshot"))
		jailoc(ctx, t, agentSock, "reload", workspaceName)
		if got := mustGuest(ctx, t, "echo gpg-ok | gpg --batch --clearsign | gpg --batch --verify 2>&1"); !strings.Contains(got, "vmtest@example.com") {
			t.Fatalf("gpg sign/verify = %q", got)
		}

		// Hold an open connection to the guest GPG socket while reload turns
		// gpg_agent off; disabling the relay must close the open connection
		// and remove the socket.
		mustGuest(ctx, t, `python3 - <<'PY' >/tmp/gpg-revoke.out 2>&1 &
import socket
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.settimeout(15)
s.connect("/run/user/1000/gnupg/S.gpg-agent")
assert b"OK" in s.recv(256)
open("/tmp/gpg-connected", "w").write("1")
while s.recv(256):
    pass
open("/tmp/gpg-closed", "w").write("1")
PY
for i in $(seq 1 50); do test -f /tmp/gpg-connected && break; sleep 0.1; done
test -f /tmp/gpg-connected`)

		writeConfig(t, fmt.Sprintf("snapshots = [%q]", snapshot+":/home/agent/.vmtest-snapshot"))
		jailoc(ctx, t, agentSock, "reload", workspaceName)
		mustGuest(ctx, t, `for i in $(seq 1 50); do test -f /tmp/gpg-closed && break; sleep 0.1; done
test -f /tmp/gpg-closed && test ! -e /run/user/1000/gnupg/S.gpg-agent`)
	})

	t.Run("Docker", func(t *testing.T) {
		if got := mustGuest(ctx, t, "docker run --rm alpine:3.20 echo docker-ok"); !strings.HasSuffix(got, "docker-ok") {
			t.Fatalf("docker run = %q", got)
		}
	})

	t.Run("published port", func(t *testing.T) {
		mustGuest(ctx, t, "cd /tmp && echo port-ok > index.html && setsid -f python3 -m http.server 8080 --bind 0.0.0.0 >/dev/null 2>&1")
		var body string
		for range 30 {
			resp, err := http.Get("http://127.0.0.1:" + hostPort + "/index.html") //nolint:gosec,noctx // G107: fixed test URL
			if err == nil {
				b, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				body = strings.TrimSpace(string(b))
				if body == "port-ok" {
					return
				}
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("published port answered %q", body)
	})

	t.Run("reload re-copies snapshots and applies env", func(t *testing.T) {
		if got := mustGuest(ctx, t, "cat ~/.vmtest-snapshot"); got != "first" {
			t.Fatalf("snapshot = %q", got)
		}
		if out, err := guest(ctx, t, "echo x > ~/.vmtest-snapshot"); err == nil {
			t.Fatalf("snapshot writable: %s", out)
		}
		if err := os.WriteFile(snapshot, []byte("second\n"), 0o600); err != nil { //nolint:gosec // G703: test directory
			t.Fatal(err)
		}
		extra := filepath.Join(home, "extra.txt")
		if err := os.WriteFile(extra, []byte("extra\n"), 0o600); err != nil { //nolint:gosec // G703: test directory
			t.Fatal(err)
		}
		writeConfig(t, fmt.Sprintf(`snapshots = ["%s:/home/agent/.vmtest-snapshot", "%s:/home/agent/.config/vmtest/extra.txt"]
env = ["VMTEST_RELOADED=yes"]`, snapshot, extra))
		if out := jailoc(ctx, t, agentSock, "reload", workspaceName); strings.Contains(out, "jailoc restart") {
			t.Fatalf("reload asks for a restart:\n%s", out)
		}
		if got := mustGuest(ctx, t, "cat ~/.vmtest-snapshot ~/.config/vmtest/extra.txt"); got != "second\nextra" {
			t.Fatalf("snapshots after reload = %q", got)
		}
		if got := mustGuest(ctx, t, `/.jailoc/jailoc-guest run -- sh -c 'echo "$VMTEST_RELOADED"'`); got != "yes" {
			t.Fatalf("env after reload = %q", got)
		}

		writeConfig(t, fmt.Sprintf(`snapshots = ["%s:/home/agent/.vmtest-snapshot"]`, snapshot))
		jailoc(ctx, t, agentSock, "reload", workspaceName)
		if out, err := guest(ctx, t, "test -e ~/.config/vmtest/extra.txt"); err == nil {
			t.Fatalf("removed snapshot still present: %s", out)
		}
		if got := mustGuest(ctx, t, `/.jailoc/jailoc-guest run -- sh -c 'echo "${VMTEST_RELOADED:-unset}"'`); got != "unset" {
			t.Fatalf("removed env after reload = %q", got)
		}
	})

	t.Run("service restart ends detached children", func(t *testing.T) {
		// The launcher starts a child in a session of its own that holds a
		// port, like a Node launcher with detached: true. When only the
		// launcher dies, the restarted service must find the port free.
		script := filepath.Join(project, "vmtest-service.py")
		if err := os.WriteFile(script, []byte(`import os, socket, sys
with open("/tmp/vmtest-svc.launcher", "w") as f:
    f.write(str(os.getpid()))
pid = os.fork()
if pid == 0:
    os.setsid()
    s = socket.socket()
    # Like real servers: TIME_WAIT left by the probes below must not block
    # the port, while a child still listening on it does.
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("127.0.0.1", 7777))
    s.listen()
    with open("/tmp/vmtest-svc.child", "w") as f:
        f.write(str(os.getpid()))
    while True:
        s.accept()[0].close()
os.waitpid(pid, 0)
sys.exit(1)
`), 0o600); err != nil { //nolint:gosec // G703: test directory
			t.Fatal(err)
		}
		writeConfig(t, fmt.Sprintf(`snapshots = ["%s:/home/agent/.vmtest-snapshot"]
services = [{ name = "vmtest", command = ["python3", %q] }]`, snapshot, script))
		if out := jailoc(ctx, t, agentSock, "reload", workspaceName); strings.Contains(out, "jailoc restart") {
			t.Fatalf("reload asks for a restart:\n%s", out)
		}

		// pids waits for the service to hold the port with a child other
		// than notChild and returns the launcher and the child.
		pids := func(notChild string) (string, string) {
			t.Helper()
			var out string
			for range 60 {
				out, _ = guest(ctx, t, `python3 -c "import socket; socket.create_connection(('127.0.0.1', 7777), 1)" && echo "$(cat /tmp/vmtest-svc.launcher) $(cat /tmp/vmtest-svc.child)"`)
				if f := strings.Fields(out); len(f) == 2 && f[1] != notChild {
					return f[0], f[1]
				}
				time.Sleep(time.Second)
			}
			t.Fatalf("service does not hold port 7777 with a new child: %q\n%s", out, mustGuest(ctx, t, "sudo -n cat /var/log/jailoc-service-vmtest.log || true"))
			return "", ""
		}
		launcher, child := pids("")
		mustGuest(ctx, t, "kill -KILL "+launcher)
		_, next := pids(child)
		if out, err := guest(ctx, t, "test -d /proc/"+child); err == nil {
			t.Fatalf("detached child %s outlived the restart: %s", child, out)
		}

		writeConfig(t, fmt.Sprintf(`snapshots = ["%s:/home/agent/.vmtest-snapshot"]`, snapshot))
		jailoc(ctx, t, agentSock, "reload", workspaceName)
		if out, err := guest(ctx, t, "test -d /proc/"+next+" || test -d /sys/fs/cgroup/jailoc.services/vmtest"); err == nil {
			t.Fatalf("removed service left its child %s or its cgroup: %s", next, out)
		}
	})

	t.Run("restart keeps home and Docker data", func(t *testing.T) {
		mustGuest(ctx, t, "echo persisted > ~/.cache/marker")
		jailoc(ctx, t, agentSock, "down", workspaceName)
		if out := jailoc(ctx, t, agentSock, "status", workspaceName); !strings.Contains(out, "stopped") {
			t.Fatalf("status after down:\n%s", out)
		}
		start := time.Now()
		jailoc(ctx, t, agentSock, "up", workspaceName)
		t.Logf("cached up: %s", time.Since(start).Round(time.Second))
		if got := mustGuest(ctx, t, "cat ~/.cache/marker"); got != "persisted" {
			t.Fatalf("home marker = %q", got)
		}
		// dockerd starts in the background after the VM is up.
		if got := mustGuest(ctx, t, "for i in $(seq 1 60); do docker info >/dev/null 2>&1 && break; sleep 0.5; done; docker image ls --format '{{.Repository}}:{{.Tag}}'"); !strings.Contains(got, "alpine:3.20") {
			t.Fatalf("docker images after restart = %q", got)
		}
	})

	t.Run("IPv6 off by default", func(t *testing.T) {
		writeNetworkConfig(t, fmt.Sprintf(`snapshots = ["%s:/home/agent/.vmtest-snapshot"]`, snapshot), false)
		jailoc(ctx, t, agentSock, "restart", workspaceName)
		if got := mustGuest(ctx, t, "cat /proc/sys/net/ipv6/conf/eth0/disable_ipv6"); got != "1" {
			t.Fatalf("eth0 disable_ipv6 = %q, want 1", got)
		}
		if got := mustGuest(ctx, t, "curl -sS -m 20 -o /dev/null -w '%{http_code}' https://example.com"); got != "200" {
			t.Fatalf("public https over IPv4 = %q", got)
		}
		// Guest root restores the IPv6 address and route the guest sets up
		// when IPv6 is on; the broker still has to refuse the traffic.
		mustGuest(ctx, t, `sudo -n python3 - <<'PY'
import errno
import socket
import struct

with open("/proc/sys/net/ipv6/conf/eth0/disable_ipv6", "w") as f:
    f.write("0")
index = socket.if_nametoindex("eth0")

def attr(kind, data):
    size = 4 + len(data)
    return struct.pack("=HH", size, kind) + data + b"\0" * (-size % 4)

def request(kind, body):
    with socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, socket.NETLINK_ROUTE) as nl:
        # NLM_F_REQUEST | NLM_F_ACK | NLM_F_REPLACE | NLM_F_CREATE
        nl.send(struct.pack("=IHHII", 16 + len(body), kind, 0x1 | 0x4 | 0x100 | 0x400, 1, 0) + body)
        reply = nl.recv(4096)
        code = struct.unpack_from("=i", reply, 16)[0]
        assert code == 0, (kind, code)

# RTM_NEWADDR fd00:127::2/64 with IFA_F_NODAD and IFA_ADDRESS.
request(20, struct.pack("=BBBBI", socket.AF_INET6, 64, 0x02, 0, index)
        + attr(1, socket.inet_pton(socket.AF_INET6, "fd00:127::2")))
# RTM_NEWROUTE default via fe80::1 on eth0 in the main table.
request(24, struct.pack("=BBBBBBBBI", socket.AF_INET6, 0, 0, 0, 254, 3, 0, 1, 0)
        + attr(5, socket.inet_pton(socket.AF_INET6, "fe80::1"))
        + attr(4, struct.pack("=I", index)))

with socket.socket(socket.AF_INET6, socket.SOCK_STREAM) as conn:
    conn.settimeout(5)
    result = conn.connect_ex(("2606:4700:4700::1111", 443))
    assert result == errno.ECONNREFUSED, result
print("ipv6-denied-ok")
PY`)
		if traffic := jailoc(ctx, t, agentSock, "traffic", "-n", "-1", "--json"); !strings.Contains(traffic, `"reason":"ipv6-disabled"`) {
			t.Fatalf("traffic log misses the IPv6 denial:\n%s", tail([]byte(traffic), 4000))
		}
	})
}
