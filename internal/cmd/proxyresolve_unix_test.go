//go:build darwin || linux

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/config"
	"github.com/seznam/jailoc/internal/proxyhost"
)

const (
	resolvTestIP         = "/usr/sbin/ip"
	resolvTestResolvectl = "/usr/bin/resolvectl"
)

// useResolved makes the Linux host look like one where applications use an
// active systemd-resolved and both tools are installed.
func (h *hostHarness) useResolved() {
	h.t.Helper()
	h.resolvedActive = true
	h.files["/etc/resolv.conf"] = []byte("nameserver 127.0.0.53\noptions edns0\n")
	h.tools = map[string]string{"ip": resolvTestIP, "resolvectl": resolvTestResolvectl}
}

func (h *hostHarness) unit() string {
	h.t.Helper()
	return string(h.files[proxyhost.ServiceUnitPath(h.goos)])
}

func TestProxyInstallLinuxResolvedUsesDNSLink(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.useResolved()

	out := h.mustRun("install", "--yes")

	if h.hosts() != hostTestOriginal {
		t.Errorf("a resolver install changed the hosts file:\n%s", h.hosts())
	}
	if len(h.priv) != 1 {
		t.Fatalf("privileged calls = %d, want 1", len(h.priv))
	}
	call := h.priv[0]
	if strings.Contains(call.script, `write_hosts "$`) || strings.Contains(call.script, "JAILOC_RESOLVER") {
		t.Errorf("a link install writes neither hosts nor a resolver file:\n%s", call.script)
	}
	unit := string(call.files["JAILOC_UNIT_SRC"])
	for _, want := range []string{
		resolvTestIP + " link add jailoc0 type dummy && " + resolvTestIP + " link set jailoc0 alias jailoc-proxy-dns",
		"exists and was not created by jailoc",
		"ExecStartPre=" + resolvTestResolvectl + " dns jailoc0 127.0.0.1:5399\n",
		"ExecStartPre=" + resolvTestResolvectl + " domain jailoc0 ~jailoc.local\n",
		"ExecStopPost=/bin/sh -c 'if " + resolvTestIP + " link show jailoc0",
		"ExecStart=/usr/local/libexec/jailoc-listener-broker --uid 501 --http-port 80 --https-port 443\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if st := h.installState(); !st.DNSLink || st.ResolverFile || st.DNSPort != config.DefaultProxyDNSPort || len(st.HostsLedger) != 0 {
		t.Errorf("state = %+v, want the DNS link and port recorded, no hosts ledger", st)
	}
	assertContains(t, out, "resolve through the network link jailoc0")

	// Routes added later need no install: the link and the unit are unchanged
	// and no host name is written (the system CA is installed again, as on
	// every Linux install).
	if err := os.WriteFile(config.ConfigPath(), []byte(hostTestConfig+"\n[workspaces.desk.proxy]\nweb = 6080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.priv = nil
	h.mustRun("install", "--yes")
	for _, call := range h.priv {
		for _, bad := range []string{"systemctl", `write_hosts "$`} {
			if strings.Contains(call.script, bad) {
				t.Errorf("a new route needed %q under wildcard resolution:\n%s", bad, call.script)
			}
		}
	}
	if h.hosts() != hostTestOriginal {
		t.Errorf("a new route changed the hosts file:\n%s", h.hosts())
	}
}

func TestProxyInstallSummaryNamesTheResolutionChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		goos  string
		setup func(h *hostHarness)
		want  []string
	}{
		{"darwin", "darwin", func(*hostHarness) {}, []string{"write /etc/resolver/jailoc.local", "127.0.0.1:5399", "flush the DNS cache"}},
		{"linux link", "linux", (*hostHarness).useResolved, []string{"network link jailoc0", "127.0.0.1:5399", "for jailoc.local only", resolvTestIP, resolvTestResolvectl}},
		{"linux hosts", "linux", func(*hostHarness) {}, []string{"entries instead of the resolver", "systemd-resolved is not active", "proxy host name block(s)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := useHostHarness(t, tc.goos, hostTestConfig, hostTestOriginal)
			tc.setup(h)
			var shown bytes.Buffer
			currentProxyHostDeps.prompt = func(bool) *promptIO {
				return &promptIO{in: strings.NewReader("n\n"), out: &shown, accessible: true}
			}
			if _, err := h.run("install"); err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				assertContains(t, shown.String(), want)
			}
		})
	}
}

func TestProxyInstallLinuxFallsBackToHosts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(h *hostHarness)
		reason string
	}{
		{"systemd-resolved is not active", func(h *hostHarness) {
			h.useResolved()
			h.resolvedActive = false
		}, "systemd-resolved is not active"},
		{"applications bypass systemd-resolved", func(h *hostHarness) {
			h.useResolved()
			h.files["/etc/resolv.conf"] = []byte("nameserver 192.0.2.1\n")
		}, "does not name the systemd-resolved stub"},
		{"mDNS answers .local first", func(h *hostHarness) {
			h.useResolved()
			h.files["/etc/nsswitch.conf"] = []byte("hosts: files mdns4_minimal [NOTFOUND=return] dns\n")
		}, "mdns_minimal [NOTFOUND=return]"},
		{"no ip", func(h *hostHarness) {
			h.useResolved()
			delete(h.tools, "ip")
		}, "find ip"},
		{"no resolvectl", func(h *hostHarness) {
			h.useResolved()
			delete(h.tools, "resolvectl")
		}, "find resolvectl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
			tc.setup(h)

			out := h.mustRun("install", "--yes")

			wantHostRecords(t, h.hosts(), "app.jailoc.local", "api.app.jailoc.local", "app.app.jailoc.local")
			assertContains(t, out, "Using "+h.hostsPath+" entries for the proxy names")
			assertContains(t, out, tc.reason)
			unit := string(h.priv[0].files["JAILOC_UNIT_SRC"])
			if strings.Contains(unit, "jailoc0") || strings.Contains(unit, "ExecStartPre") {
				t.Errorf("a hosts install manages a link:\n%s", unit)
			}
			if st := h.installState(); st.DNSLink || st.ResolverFile || st.DNSPort != 0 || len(st.HostsLedger) == 0 {
				t.Errorf("state = %+v, want only the hosts ledger", st)
			}
		})
	}
}

func TestProxyInstallSwitchToResolverRemovesHostsBlock(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.mustRun("install", "--yes")
	wantHostRecords(t, h.hosts(), "app.jailoc.local")
	oldUnit := h.unit()

	h.useResolved()
	h.priv = nil
	out := h.mustRun("install", "--yes")

	if h.hosts() != hostTestOriginal {
		t.Errorf("the hosts block was not removed byte for byte:\n%q", h.hosts())
	}
	if len(h.priv) != 1 {
		t.Fatalf("privileged calls = %d, want 1", len(h.priv))
	}
	call := h.priv[0]
	if !strings.Contains(call.script, `write_hosts "$`) || !strings.Contains(call.script, "systemctl restart") {
		t.Errorf("the switch must rewrite hosts and restart the service with the new unit:\n%s", call.script)
	}
	if strings.Contains(call.script, "ip link del") {
		t.Errorf("a switch to the link has no stale link to drop:\n%s", call.script)
	}
	if h.unit() == oldUnit || !strings.Contains(h.unit(), "jailoc0") {
		t.Errorf("the unit did not change to manage the link:\n%s", h.unit())
	}
	if st := h.installState(); len(st.HostsLedger) != 0 || !st.DNSLink {
		t.Errorf("state = %+v, want the link and no hosts ledger", st)
	}
	assertContains(t, out, "Updated "+h.hostsPath)
}

func TestProxyInstallKeepsLinkCleanupUntilConfirmed(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.useResolved()
	h.mustRun("install", "--yes")

	// The switch to hosts writes the new unit, then fails before the old link
	// is confirmed gone.
	h.resolvedActive = false
	h.priv = nil
	h.privErr, h.privErrApplied = errors.New("systemctl enable failed"), true
	if _, err := h.run("install", "--yes"); err == nil {
		t.Fatal("install succeeded, want the privileged failure")
	}
	if st := h.installState(); !st.PendingDNSLinkCleanup || st.DNSLink {
		t.Fatalf("state after the failure = %+v, want the link cleanup pending", st)
	}

	// The retry finds the service current and still removes the old link.
	h.privErr, h.privErrApplied = nil, false
	h.priv = nil
	h.mustRun("install", "--yes")
	if len(h.priv) != 1 {
		t.Fatalf("privileged calls = %d, want 1 for the pending cleanup", len(h.priv))
	}
	call := h.priv[0]
	if strings.Contains(call.script, "systemctl restart") {
		t.Errorf("the current service was restarted:\n%s", call.script)
	}
	if !strings.Contains(call.script, `ip link del "$JAILOC_DNS_LINK"`) || call.env["JAILOC_DNS_LINK"] != "jailoc0" {
		t.Errorf("the pending link cleanup did not run (env %v):\n%s", call.env, call.script)
	}
	if st := h.installState(); st.PendingDNSLinkCleanup || st.DNSLink {
		t.Errorf("state after the retry = %+v, want no link and no pending cleanup", st)
	}
}

func TestProxyInstallSwitchBackToHostsDropsLink(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.useResolved()
	h.mustRun("install", "--yes")

	h.resolvedActive = false
	h.priv = nil
	h.mustRun("install", "--yes")

	wantHostRecords(t, h.hosts(), "app.jailoc.local")
	call := h.priv[0]
	// The restarted unit no longer has ExecStopPost, so the script removes the
	// link the old unit created.
	if !strings.Contains(call.script, `ip link del "$JAILOC_DNS_LINK"`) || call.env["JAILOC_DNS_LINK"] != "jailoc0" {
		t.Errorf("the stale link is not removed (env %v):\n%s", call.env, call.script)
	}
	if strings.Index(call.script, "systemctl restart") > strings.Index(call.script, "ip link del") {
		t.Errorf("the link must be dropped after the restart:\n%s", call.script)
	}
	if st := h.installState(); st.DNSLink || len(st.HostsLedger) == 0 {
		t.Errorf("state = %+v, want the hosts ledger and no link", st)
	}
}

func TestProxyInstallDNSPortChange(t *testing.T) {
	const withPort = "[proxy]\ndns_port = 5400\n\n" + hostTestConfig

	t.Run("darwin rewrites only the resolver file", func(t *testing.T) {
		h := useHostHarness(t, "darwin", hostTestConfig, hostTestOriginal)
		h.mustRun("install", "--yes")
		if err := os.WriteFile(config.ConfigPath(), []byte(withPort), 0o600); err != nil {
			t.Fatal(err)
		}
		h.priv = nil

		h.mustRun("install", "--yes")

		if !bytes.Equal(h.files[proxyhost.ResolverFilePath], proxyhost.RenderResolverFile(5400)) {
			t.Errorf("resolver file = %q", h.files[proxyhost.ResolverFilePath])
		}
		if len(h.priv) != 1 || strings.Contains(h.priv[0].script, "launchctl") {
			t.Fatalf("a dns_port change must not restart the broker service: %+v", h.priv)
		}
		if got, want := h.priv[0].env["JAILOC_RESOLVER_PREV_SHA256"], sha256Hex(proxyhost.RenderResolverFile(config.DefaultProxyDNSPort)); got != want {
			t.Errorf("JAILOC_RESOLVER_PREV_SHA256 = %q, want the hash of the file it replaces", got)
		}
		if st := h.installState(); st.DNSPort != 5400 {
			t.Errorf("state DNSPort = %d, want 5400", st.DNSPort)
		}
	})

	t.Run("linux link reinstalls the unit", func(t *testing.T) {
		h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
		h.useResolved()
		h.mustRun("install", "--yes")
		h.priv = nil
		h.mustRun("install", "--yes")
		for _, call := range h.priv {
			if strings.Contains(call.script, "systemctl") {
				t.Fatalf("an unchanged install restarted the service:\n%s", call.script)
			}
		}
		h.priv = nil
		if err := os.WriteFile(config.ConfigPath(), []byte(withPort), 0o600); err != nil {
			t.Fatal(err)
		}

		h.mustRun("install", "--yes")

		if len(h.priv) != 1 || !strings.Contains(h.priv[0].script, "systemctl restart") {
			t.Fatalf("a dns_port change must restart the service with the new unit: %+v", h.priv)
		}
		if !strings.Contains(h.unit(), "resolvectl dns jailoc0 127.0.0.1:5400\n") {
			t.Errorf("unit does not point at the new port:\n%s", h.unit())
		}
	})
}

func TestProxyInstallRefusesForeignResolverFile(t *testing.T) {
	h := useHostHarness(t, "darwin", hostTestConfig, hostTestOriginal)
	foreign := []byte("nameserver 192.0.2.53\n")
	h.files[proxyhost.ResolverFilePath] = foreign

	_, err := h.run("install", "--yes")

	if err == nil || !strings.Contains(err.Error(), "was not written by jailoc; refusing to overwrite it") {
		t.Fatalf("error = %v", err)
	}
	if len(h.priv) != 0 || !bytes.Equal(h.files[proxyhost.ResolverFilePath], foreign) {
		t.Errorf("a foreign resolver file reached the privileged step or was replaced (%d calls)", len(h.priv))
	}
}

func TestProxyInstallStaleResolverFileIsNotReplaced(t *testing.T) {
	h := useHostHarness(t, "darwin", hostTestConfig, hostTestOriginal)
	h.beforePriv = func() { h.files[proxyhost.ResolverFilePath] = []byte("nameserver 192.0.2.53\n") }

	_, err := h.run("install", "--yes")

	if err == nil || !strings.Contains(err.Error(), "appeared while waiting for confirmation") {
		t.Fatalf("error = %v", err)
	}
	if got := h.files[proxyhost.ResolverFilePath]; string(got) != "nameserver 192.0.2.53\n" {
		t.Errorf("a file that appeared meanwhile was overwritten: %q", got)
	}
}

func TestProxyUninstallResolverFile(t *testing.T) {
	t.Run("our file is removed", func(t *testing.T) {
		h := useHostHarness(t, "darwin", hostTestConfig, hostTestOriginal)
		h.mustRun("install", "--yes")
		h.priv = nil

		out := h.mustRun("uninstall", "--yes")

		if _, ok := h.files[proxyhost.ResolverFilePath]; ok {
			t.Error("the resolver file is still there")
		}
		assertContains(t, out, "Removed /etc/resolver/jailoc.local.")
		if _, err := os.Stat(proxyInstallStatePath()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("install.json still exists (%v)", err)
		}
	})

	t.Run("a file jailoc did not write is left alone", func(t *testing.T) {
		h := useHostHarness(t, "darwin", hostTestConfig, hostTestOriginal)
		h.mustRun("install", "--yes")
		foreign := []byte("nameserver 192.0.2.53\n")
		h.files[proxyhost.ResolverFilePath] = foreign
		h.priv = nil

		out := h.mustRun("uninstall", "--yes")

		if !bytes.Equal(h.files[proxyhost.ResolverFilePath], foreign) {
			t.Errorf("a foreign resolver file was removed or changed: %q", h.files[proxyhost.ResolverFilePath])
		}
		for _, call := range h.priv {
			if strings.Contains(call.script, "JAILOC_RESOLVER") {
				t.Errorf("the script touches a resolver file jailoc did not write:\n%s", call.script)
			}
		}
		assertContains(t, out, "not removing /etc/resolver/jailoc.local because jailoc did not write it")
	})

	t.Run("a file changed after planning is not removed", func(t *testing.T) {
		h := useHostHarness(t, "darwin", hostTestConfig, hostTestOriginal)
		h.mustRun("install", "--yes")
		h.beforePriv = func() { h.files[proxyhost.ResolverFilePath] = []byte("nameserver 192.0.2.53\n") }

		_, err := h.run("uninstall", "--yes")

		if err == nil || !strings.Contains(err.Error(), "is not the file jailoc expected") {
			t.Fatalf("error = %v", err)
		}
		if got := string(h.files[proxyhost.ResolverFilePath]); got != "nameserver 192.0.2.53\n" {
			t.Errorf("resolver file = %q", got)
		}
		if st := h.installState(); !st.ResolverFile {
			t.Errorf("the failed removal was forgotten: %+v", st)
		}
	})
}

func TestProxyUninstallLinuxLink(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.useResolved()
	h.mustRun("install", "--yes")
	h.priv = nil

	h.mustRun("uninstall", "--yes")

	call := h.priv[0]
	if !strings.Contains(call.script, `ip link del "$JAILOC_DNS_LINK"`) || call.env["JAILOC_DNS_LINK"] != "jailoc0" {
		t.Errorf("the link is not removed (env %v):\n%s", call.env, call.script)
	}
	if strings.Index(call.script, "stop_service\n") > strings.Index(call.script, "ip link del") {
		t.Errorf("the link must be removed after the service stopped:\n%s", call.script)
	}
	if _, err := os.Stat(proxyInstallStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("install.json still exists (%v)", err)
	}
}

func TestProxyUninstallHostsFallbackKeepsHostsCleanup(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.mustRun("install", "--yes")
	h.priv = nil

	h.mustRun("uninstall", "--yes")

	call := h.priv[0]
	if !strings.Contains(call.script, `write_hosts "$`) || strings.Contains(call.script, "ip link del") || strings.Contains(call.script, "JAILOC_RESOLVER") {
		t.Errorf("a hosts install is reverted through hosts only:\n%s", call.script)
	}
	if h.hosts() != hostTestOriginal {
		t.Errorf("hosts not restored byte for byte:\n%q", h.hosts())
	}
}

func TestProxyStatusLinuxLink(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.useResolved()
	h.mustRun("install", "--yes")

	out := h.mustRunStatus()
	assertContains(t, out, "DNS link (jailoc0): present (its DNS settings are set by the service and not checked); DNS listener: the proxy is not running")
	if strings.Contains(out, "Hosts (") {
		t.Errorf("status looks for host names after a link install:\n%s", out)
	}

	h.commandErr = func(args []string) error {
		if args[0] == "ip" {
			return errors.New("Device \"jailoc0\" does not exist.")
		}
		return nil
	}
	assertContains(t, h.mustRunStatus(), "DNS link (jailoc0): not found; run `jailoc proxy install`")
	if !h.hasCommand("ip", "link", "show", "jailoc0") {
		t.Errorf("the link was not looked up: %v", h.commands)
	}
}

func TestProxyStatusHostsFallbackKeepsHostsReport(t *testing.T) {
	h := useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
	h.mustRun("install", "--yes")
	out := h.mustRunStatus()
	assertContains(t, out, "Hosts ("+h.hostsPath+"): all 3 proxy host names present")
	if strings.Contains(out, "Resolver (") || strings.Contains(out, "DNS link") {
		t.Errorf("status reports a resolver the install did not set up:\n%s", out)
	}
}

func TestWarnProxyNameResolution(t *testing.T) {
	t.Run("hosts mode warns about missing host names", func(t *testing.T) {
		useHostHarness(t, "linux", hostTestConfig, hostTestOriginal)
		ws := mustResolveHostTestWorkspace(t, "app")
		var errw bytes.Buffer
		warnProxyNameResolution(&errw, ws)
		assertContains(t, errw.String(), "/etc/hosts is missing proxy hostnames")
	})

	t.Run("resolver mode ignores /etc/hosts", func(t *testing.T) {
		h := useHostHarness(t, "darwin", hostTestConfig, hostTestOriginal)
		ws := mustResolveHostTestWorkspace(t, "app")
		h.mustRun("install", "--yes")
		var errw bytes.Buffer
		warnProxyNameResolution(&errw, ws)
		if errw.Len() != 0 {
			t.Errorf("warning with the resolver file in place: %q", errw.String())
		}

		delete(h.files, proxyhost.ResolverFilePath)
		warnProxyNameResolution(&errw, ws)
		assertContains(t, errw.String(), "/etc/resolver/jailoc.local is missing")
		if strings.Contains(errw.String(), "/etc/hosts") {
			t.Errorf("resolver mode warns about /etc/hosts: %q", errw.String())
		}

		errw.Reset()
		h.files[proxyhost.ResolverFilePath] = proxyhost.RenderResolverFile(5399)
		h.proxy = &proxyState{PID: 1}
		warnProxyNameResolution(&errw, ws)
		assertContains(t, errw.String(), "the proxy has no DNS listener")
		h.proxy = &proxyState{PID: 1, DNSListen: "127.0.0.1:5399"}
		errw.Reset()
		warnProxyNameResolution(&errw, ws)
		if errw.Len() != 0 {
			t.Errorf("warning although the DNS listener runs: %q", errw.String())
		}
	})
}

func TestProxyResolverScriptsAreConstant(t *testing.T) {
	t.Parallel()
	install := proxyInstallScript(proxyInstallSteps{goos: "darwin", service: true, resolverFile: true})
	uninstall := proxyUninstallScript(proxyUninstallSteps{goos: "darwin", service: true, resolverFile: true})
	for name, script := range map[string]string{"install": install, "uninstall": uninstall} {
		if strings.Contains(script, proxyhost.ResolverFilePath) || strings.Contains(script, proxyhost.DNSLinkName) {
			t.Errorf("%s: a path or link name is interpolated into the script", name)
		}
		for _, want := range []string{"dscacheutil -flushcache || true", "killall -HUP mDNSResponder || true"} {
			assertContains(t, script, want)
		}
	}
	assertContains(t, install, `install_file 0644 "$JAILOC_RESOLVER_SRC" "$JAILOC_RESOLVER_DST" "$JAILOC_RESOLVER_SHA256" "$JAILOC_RESOLVER_PREV_SHA256"`)
	assertContains(t, uninstall, `remove_ca_file "$JAILOC_RESOLVER_DST" "$JAILOC_RESOLVER_EXPECTED_SHA256"`)
	for _, steps := range []string{
		proxyInstallScript(proxyInstallSteps{goos: "darwin", service: true}),
		proxyUninstallScript(proxyUninstallSteps{goos: "darwin", service: true}),
		proxyInstallScript(proxyInstallSteps{goos: "linux", service: true, dropDNSLink: false}),
	} {
		if strings.Contains(steps, "JAILOC_RESOLVER") || strings.Contains(steps, "ip link del") || strings.Contains(steps, "dscacheutil") {
			t.Errorf("a step that was not asked for is in the script:\n%s", steps)
		}
	}
}

func TestProxyDNSCacheFlushIsBestEffort(t *testing.T) {
	stubDir := shortTempDir(t, "rs")
	logPath := filepath.Join(stubDir, "log")
	for _, name := range []string{"dscacheutil", "killall"} {
		stub := "#!/bin/sh\necho \"" + name + " $*\" >> \"" + logPath + "\"\nexit 1\n"
		if err := os.WriteFile(filepath.Join(stubDir, name), []byte(stub), 0o755); err != nil { //nolint:gosec // G306: test stub command
			t.Fatal(err)
		}
	}
	out, err := runHelperScript(t, proxyDNSCacheFlush, map[string]string{"PATH": stubDir + string(os.PathListSeparator) + "/usr/bin:/bin"})
	if err != nil {
		t.Fatalf("a failing flush ended the script: %v\n%s", err, out)
	}
	logged, err := os.ReadFile(logPath) //nolint:gosec // G304: log file in a test directory
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"dscacheutil -flushcache", "killall -HUP mDNSResponder"} {
		assertContains(t, string(logged), want)
	}
}

func TestProxyDropDNSLinkOnlyRemovesJailocLink(t *testing.T) {
	details := func(kind, alias string) string {
		s := "7: jailoc0: <BROADCAST,NOARP> mtu 1500 qdisc noop state DOWN mode DEFAULT group default qlen 1000\n" +
			"    link/ether 4e:00:00:00:00:01 brd ff:ff:ff:ff:ff:ff promiscuity 0 minmtu 0 maxmtu 0 \n" +
			"    " + kind + " addrgenmode eui64 numtxqueues 1 numrxqueues 1 \n"
		if alias != "" {
			s += "    alias " + alias + "\n"
		}
		return s
	}
	const (
		absentErr = `Device "jailoc0" does not exist.`
		otherErr  = "RTNETLINK answers: Operation not permitted"
	)
	for _, tc := range []struct {
		name     string
		show     string // stdout of ip -d link show
		showErr  string // stderr of ip link show; non-empty means it fails
		delExit  int
		noIP     bool
		wantDel  bool
		wantErr  bool
		wantNote string // text the error output must contain
	}{
		{name: "jailoc link is removed", show: details("dummy", "jailoc-proxy-dns"), wantDel: true},
		{name: "absent link", showErr: absentErr},
		{name: "foreign link stays", show: details("vxlan id 7", "")},
		{name: "alias with the jailoc alias as a suffix stays", show: details("dummy", "other jailoc-proxy-dns")},
		{name: "alias with the jailoc alias as a prefix stays", show: details("dummy", "jailoc-proxy-dns-other")},
		{name: "jailoc alias on another kind stays", show: details("vxlan id 7", "jailoc-proxy-dns")},
		{name: "dummy without the alias stays", show: details("dummy", "")},
		{name: "failed removal ends the script", show: details("dummy", "jailoc-proxy-dns"), delExit: 1, wantDel: true, wantErr: true},
		{name: "inspection error ends the script", showErr: otherErr, wantErr: true, wantNote: "cannot tell whether"},
		{name: "missing ip ends the script", noIP: true, wantErr: true, wantNote: "cannot tell whether"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubDir := shortTempDir(t, "dl")
			logPath := filepath.Join(stubDir, "log")
			path := stubDir
			if tc.noIP {
				grep, err := exec.LookPath("grep")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(grep, filepath.Join(stubDir, "grep")); err != nil {
					t.Fatal(err)
				}
			} else {
				probe := "exit 0"
				if tc.showErr != "" {
					probe = fmt.Sprintf("echo %q >&2; exit 1", tc.showErr)
				}
				detailsPath := filepath.Join(stubDir, "details")
				if err := os.WriteFile(detailsPath, []byte(tc.show), 0o600); err != nil {
					t.Fatal(err)
				}
				stub := fmt.Sprintf("#!/bin/sh\necho \"ip $*\" >> %q\ncase \"$*\" in\n*\"-d link show\"*) cat %q; exit 0;;\n*\"link show\"*) %s;;\n*\"link del\"*) exit %d;;\nesac\n", logPath, detailsPath, probe, tc.delExit)
				if err := os.WriteFile(filepath.Join(stubDir, "ip"), []byte(stub), 0o755); err != nil { //nolint:gosec // G306: test stub command
					t.Fatal(err)
				}
				path += string(os.PathListSeparator) + "/usr/bin:/bin"
			}
			out, err := runHelperScript(t, proxyDropDNSLink, map[string]string{
				"PATH":            path,
				"JAILOC_DNS_LINK": "jailoc0",
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("script error = %v, want error %v\n%s", err, tc.wantErr, out)
			}
			if tc.wantNote != "" {
				assertContains(t, out, tc.wantNote)
			}
			logged, _ := os.ReadFile(logPath) //nolint:gosec // G304: log file in a test directory; a missing log means ip never ran
			if got := strings.Contains(string(logged), "ip link del jailoc0"); got != tc.wantDel {
				t.Errorf("link del called = %v, want %v; ip calls:\n%s", got, tc.wantDel, logged)
			}
		})
	}
}
