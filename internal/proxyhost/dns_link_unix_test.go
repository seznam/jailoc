//go:build darwin || linux

package proxyhost

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeLink is what the stub ip reports about jailoc0.
type fakeLink struct {
	// details is the output of `ip -d link show jailoc0`; empty with absent
	// false and probeErr empty means the link exists.
	details  string
	absent   bool
	probeErr bool // `ip link show` fails for a reason other than absence
	delExit  int
}

func linkDetails(kind, alias string) string {
	s := "7: jailoc0: <BROADCAST,NOARP> mtu 1500 qdisc noop state DOWN mode DEFAULT group default qlen 1000\n" +
		"    link/ether 4e:00:00:00:00:01 brd ff:ff:ff:ff:ff:ff promiscuity 0 minmtu 0 maxmtu 0 \n" +
		"    " + kind + " addrgenmode eui64 numtxqueues 1 numrxqueues 1 \n"
	if alias != "" {
		s += "    alias " + alias + "\n"
	}
	return s
}

// stubIP writes an ip command that answers for l and logs every call; it
// returns the command path and the log path.
func stubIP(t *testing.T, l fakeLink) (ipPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "details"), []byte(l.details), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath = filepath.Join(dir, "log")
	var probe string
	switch {
	case l.absent:
		probe = `echo 'Device "jailoc0" does not exist.' >&2; exit 1`
	case l.probeErr:
		probe = `echo 'RTNETLINK answers: Operation not permitted' >&2; exit 2`
	default:
		probe = "exit 0"
	}
	script := fmt.Sprintf("#!/bin/sh\necho \"ip $*\" >> %q\ncase \"$*\" in\n*\"-d link show\"*) cat %q; exit 0;;\n*\"link show\"*) %s;;\n*\"link del\"*) exit %d;;\nesac\nexit 0\n",
		logPath, filepath.Join(dir, "details"), probe, l.delExit)
	ipPath = filepath.Join(dir, "ip")
	if err := os.WriteFile(ipPath, []byte(script), 0o755); err != nil { //nolint:gosec // G306: test stub command
		t.Fatal(err)
	}
	return ipPath, logPath
}

// unitScript returns the /bin/sh -c script of the first unit line that starts
// with prefix, exactly as systemd would hand it to sh.
func unitScript(t *testing.T, ipPath, prefix string) string {
	t.Helper()
	unit, err := RenderSystemdUnitWithDNS("/usr/local/libexec/jailoc-listener-broker", 1000, 8080, 8443, &SystemdDNS{Port: 5399, IPPath: ipPath, ResolvectlPath: "/usr/bin/resolvectl"})
	if err != nil {
		t.Fatalf("render unit: %v", err)
	}
	for _, line := range strings.Split(string(unit), "\n") {
		if rest, ok := strings.CutPrefix(line, prefix+"/bin/sh -c '"); ok {
			script, ok := strings.CutSuffix(rest, "'")
			if !ok {
				t.Fatalf("unterminated script in %q", line)
			}
			for _, bad := range []string{"$", "%", `\`} {
				if strings.Contains(script, bad) {
					t.Errorf("script contains %q, which systemd would expand:\n%s", bad, script)
				}
			}
			return script
		}
	}
	t.Fatalf("no %q line in unit:\n%s", prefix, unit)
	return ""
}

func runScript(t *testing.T, script string) error {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "sh", "-e", "-c", script).CombinedOutput() //nolint:gosec // G204: script under test
	t.Logf("script output: %s", out)
	return err
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path) //nolint:gosec // G304: log file in a test directory; a missing log means ip never ran
	return string(b)
}

func TestDNSLinkClaim(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		link     fakeLink
		wantErr  bool
		wantAdd  bool
		wantKeep bool // the existing link must not be touched
	}{
		{"jailoc link is accepted", fakeLink{details: linkDetails("dummy", DNSLinkAlias)}, false, false, true},
		{"absent link is created", fakeLink{absent: true}, false, true, false},
		{"alias with the jailoc alias as a suffix is foreign", fakeLink{details: linkDetails("dummy", "other "+DNSLinkAlias)}, true, false, true},
		{"alias with the jailoc alias as a prefix is foreign", fakeLink{details: linkDetails("dummy", DNSLinkAlias+"-other")}, true, false, true},
		{"jailoc alias on another kind is foreign", fakeLink{details: linkDetails("vxlan id 7", DNSLinkAlias)}, true, false, true},
		{"dummy without the alias is foreign", fakeLink{details: linkDetails("dummy", "")}, true, false, true},
		{"alias that only mentions dummy is foreign", fakeLink{details: linkDetails("bridge", "dummy "+DNSLinkAlias)}, true, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ipPath, logPath := stubIP(t, tc.link)
			err := runScript(t, unitScript(t, ipPath, "ExecStartPre="))
			if (err != nil) != tc.wantErr {
				t.Fatalf("claim error = %v, want error %v", err, tc.wantErr)
			}
			logged := readLog(t, logPath)
			if got := strings.Contains(logged, "link add"); got != tc.wantAdd {
				t.Errorf("link add called = %v, want %v; ip calls:\n%s", got, tc.wantAdd, logged)
			}
			if tc.wantKeep && (strings.Contains(logged, "link set") || strings.Contains(logged, "link del")) {
				t.Errorf("the existing link was changed; ip calls:\n%s", logged)
			}
		})
	}

	t.Run("missing ip fails the claim", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "ip")
		if err := runScript(t, unitScript(t, missing, "ExecStartPre=")); err == nil {
			t.Fatal("claim succeeded without an ip command")
		}
	})
}

func TestDNSLinkReleaseOnStop(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		link    fakeLink
		wantDel bool
		wantErr bool
	}{
		{"jailoc link is removed", fakeLink{details: linkDetails("dummy", DNSLinkAlias)}, true, false},
		{"absent link needs nothing", fakeLink{absent: true}, false, false},
		{"alias with the jailoc alias as a suffix stays", fakeLink{details: linkDetails("dummy", "other "+DNSLinkAlias)}, false, false},
		{"alias with the jailoc alias as a prefix stays", fakeLink{details: linkDetails("dummy", DNSLinkAlias+"-other")}, false, false},
		{"jailoc alias on another kind stays", fakeLink{details: linkDetails("vxlan id 7", DNSLinkAlias)}, false, false},
		{"dummy without the alias stays", fakeLink{details: linkDetails("dummy", "")}, false, false},
		{"an inspection error is not a confirmed cleanup", fakeLink{probeErr: true, details: linkDetails("dummy", DNSLinkAlias)}, false, true},
		{"a failed removal fails the stop", fakeLink{details: linkDetails("dummy", DNSLinkAlias), delExit: 1}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ipPath, logPath := stubIP(t, tc.link)
			err := runScript(t, unitScript(t, ipPath, "ExecStopPost="))
			if (err != nil) != tc.wantErr {
				t.Fatalf("stop error = %v, want error %v", err, tc.wantErr)
			}
			if logged := readLog(t, logPath); strings.Contains(logged, "link del") != tc.wantDel {
				t.Errorf("link del called = %v, want %v; ip calls:\n%s", !tc.wantDel, tc.wantDel, logged)
			}
		})
	}

	t.Run("missing ip fails the stop", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "ip")
		if err := runScript(t, unitScript(t, missing, "ExecStopPost=")); err == nil {
			t.Fatal("stop succeeded without an ip command")
		}
	})
}
