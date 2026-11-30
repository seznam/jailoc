//go:build darwin || linux

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/seznam/jailoc/internal/proxyhost"
	"github.com/seznam/jailoc/internal/workspace"
)

// proxyResolutionMode is how the host resolves the names under jailoc.local to
// the proxy.
type proxyResolutionMode int

const (
	// resolveHosts writes one /etc/hosts entry per route, the fallback of a
	// Linux host without a usable systemd-resolved.
	resolveHosts proxyResolutionMode = iota
	// resolveResolverFile sends the whole zone to the proxy's DNS listener
	// with a macOS /etc/resolver file.
	resolveResolverFile
	// resolveDNSLink sends the whole zone to the proxy's DNS listener with a
	// systemd-resolved link that the broker service manages.
	resolveDNSLink
)

// Absolute paths a root-run unit may name for the tools it runs, in the order
// they are tried.
var (
	proxyIPCandidates         = []string{"/usr/sbin/ip", "/sbin/ip", "/usr/bin/ip", "/bin/ip"}
	proxyResolvectlCandidates = []string{"/usr/bin/resolvectl", "/bin/resolvectl", "/usr/sbin/resolvectl", "/sbin/resolvectl"}
)

// resolverFilePlan is what install does about the macOS resolver file.
type resolverFilePlan struct {
	content []byte
	// prevSHA256 is JAILOC_RESOLVER_PREV_SHA256: what the privileged script
	// must still find at the resolver file path ("missing" for no file).
	prevSHA256 string
	changed    bool
}

// proxyResolutionPlan is how install makes the proxy names resolve.
type proxyResolutionPlan struct {
	mode proxyResolutionMode
	// reason is why the hosts fallback is used instead of the resolver.
	reason string
	// dns configures the DNS link of the systemd unit in resolveDNSLink mode.
	dns      *proxyhost.SystemdDNS
	resolver resolverFilePlan
}

// wildcard reports whether the names resolve without a host entry per route.
func (p proxyResolutionPlan) wildcard() bool {
	return p.mode != resolveHosts
}

// planProxyResolution decides how the proxy names resolve: the resolver file
// on macOS, a systemd-resolved link on a Linux host where applications use
// systemd-resolved, and the hosts file anywhere else.
func planProxyResolution(ctx context.Context, d proxyHostDeps, dnsPort int) (proxyResolutionPlan, error) {
	if d.goos == "darwin" {
		r, err := planResolverFile(d, dnsPort)
		return proxyResolutionPlan{mode: resolveResolverFile, resolver: r}, err
	}
	active := d.runCommand(ctx, "systemctl", "is-active", "--quiet", "systemd-resolved") == nil
	det := proxyhost.DetectLinuxResolution(d.readFile, active)
	if !det.Resolved {
		return proxyResolutionPlan{mode: resolveHosts, reason: det.Reason}, nil
	}
	ip, err := d.findTool("ip", proxyIPCandidates...)
	if err != nil {
		return proxyResolutionPlan{mode: resolveHosts, reason: err.Error()}, nil //nolint:nilerr // a missing tool selects the fallback, it does not fail the install
	}
	resolvectl, err := d.findTool("resolvectl", proxyResolvectlCandidates...)
	if err != nil {
		return proxyResolutionPlan{mode: resolveHosts, reason: err.Error()}, nil //nolint:nilerr // a missing tool selects the fallback, it does not fail the install
	}
	return proxyResolutionPlan{mode: resolveDNSLink, dns: &proxyhost.SystemdDNS{Port: dnsPort, IPPath: ip, ResolvectlPath: resolvectl}}, nil
}

// planResolverFile plans the resolver file for dnsPort. A file that jailoc did
// not write is never replaced.
func planResolverFile(d proxyHostDeps, dnsPort int) (resolverFilePlan, error) {
	want := proxyhost.RenderResolverFile(dnsPort)
	cur, err := d.readFile(proxyhost.ResolverFilePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return resolverFilePlan{content: want, prevSHA256: "missing", changed: true}, nil
	case err != nil:
		return resolverFilePlan{}, fmt.Errorf("read resolver file %s: %w", proxyhost.ResolverFilePath, err)
	case !proxyhost.IsJailocResolverFile(cur):
		return resolverFilePlan{}, fmt.Errorf("%s already exists and was not written by jailoc; refusing to overwrite it (remove it or merge its settings by hand, then run install again)", proxyhost.ResolverFilePath)
	}
	return resolverFilePlan{content: want, prevSHA256: sha256Hex(cur), changed: !bytes.Equal(cur, want)}, nil
}

// summaryLines are the lines of the install summary about name resolution,
// each ending in a newline. hostsChanged and hostCount describe the hosts file
// plan.
func (p proxyResolutionPlan) summaryLines(d proxyHostDeps, dnsPort int, needService, hostsChanged bool, hostCount int, hostsPlan proxyhost.Plan) string {
	var b strings.Builder
	switch p.mode {
	case resolveResolverFile:
		if p.resolver.changed {
			fmt.Fprintf(&b, "  - write %s so that every name under %s resolves through the proxy's DNS listener on 127.0.0.1:%d, then flush the DNS cache (dscacheutil, mDNSResponder)\n", proxyhost.ResolverFilePath, proxyDomain, dnsPort)
		} else {
			fmt.Fprintf(&b, "  - leave %s as it is (already up to date)\n", proxyhost.ResolverFilePath)
		}
	case resolveDNSLink:
		if needService {
			fmt.Fprintf(&b, "  - let the service create the network link %s (dummy, %s) and point systemd-resolved at 127.0.0.1:%d for %s only, with %s and %s; it removes the link when it stops\n",
				proxyhost.DNSLinkName, proxyhost.DNSLinkAddr, dnsPort, proxyDomain, p.dns.IPPath, p.dns.ResolvectlPath)
		} else {
			fmt.Fprintf(&b, "  - leave the network link %s (DNS 127.0.0.1:%d for %s) as it is (already up to date)\n", proxyhost.DNSLinkName, dnsPort, proxyDomain)
		}
	default:
		fmt.Fprintf(&b, "  - use %s entries instead of the resolver: %s\n", d.hostsPath, p.reason)
	}
	switch {
	case hostsChanged && len(hostsPlan.Ledger.Owned) > 0:
		fmt.Fprintf(&b, "  - write %d proxy host name block(s) to %s (127.0.0.1 and ::1 records inside a marked block)\n", hostCount, d.hostsPath)
	case hostsChanged:
		fmt.Fprintf(&b, "  - remove the proxy block from %s\n", d.hostsPath)
	case !p.wildcard():
		fmt.Fprintf(&b, "  - leave %s as it is (%d proxy host name(s) already in place or none needed)\n", d.hostsPath, hostCount)
	}
	return b.String()
}

// proxyDNSProbeTimeout bounds the DNS query `jailoc proxy status` sends.
const proxyDNSProbeTimeout = 2 * time.Second

// probeProxyDNS sends a real query for a name under the proxy zone to the DNS
// listener on 127.0.0.1:port, bypassing the system resolver. It checks the
// listener only, not that the operating system sends queries to it.
func probeProxyDNS(ctx context.Context, port int) error {
	ctx, cancel := context.WithTimeout(ctx, proxyDNSProbeTimeout)
	defer cancel()
	addr := net.JoinHostPort(proxyLoopbackHost, strconv.Itoa(port))
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, addr)
	}}
	if _, err := r.LookupHost(ctx, "status."+proxyDomain); err != nil {
		return fmt.Errorf("query %s: %w", addr, err)
	}
	return nil
}

// proxyResolutionStatus describes how the proxy names resolve, naming what it
// checked: the resolver file by its content, the link by `ip link show`, and
// the DNS listener by a query. That the operating system uses them is not
// checked. It returns an empty label when install recorded neither, so the
// caller reports the hosts file instead.
func proxyResolutionStatus(ctx context.Context, d proxyHostDeps, st proxyhost.InstallState, dnsPort int) (label, status string) {
	switch {
	case st.ResolverFile:
		return "Resolver (" + proxyhost.ResolverFilePath + ")", resolverFileStatus(d, dnsPort) + "; " + dnsListenerStatus(ctx, d, dnsPort)
	case st.DNSLink:
		return "DNS link (" + proxyhost.DNSLinkName + ")", dnsLinkStatus(ctx, d) + "; " + dnsListenerStatus(ctx, d, dnsPort)
	}
	return "", ""
}

func resolverFileStatus(d proxyHostDeps, dnsPort int) string {
	cur, err := d.readFile(proxyhost.ResolverFilePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "missing; run `jailoc proxy install`"
	case err != nil:
		return "unreadable (" + err.Error() + ")"
	case !proxyhost.IsJailocResolverFile(cur):
		return "present, but not written by jailoc"
	case !bytes.Equal(cur, proxyhost.RenderResolverFile(dnsPort)):
		return fmt.Sprintf("present, but not for dns_port %d; run `jailoc proxy install`", dnsPort)
	}
	return fmt.Sprintf("present, sends %s to 127.0.0.1:%d (the file is checked, not that macOS uses it)", proxyDomain, dnsPort)
}

func dnsLinkStatus(ctx context.Context, d proxyHostDeps) string {
	if err := d.runCommand(ctx, "ip", "link", "show", proxyhost.DNSLinkName); err != nil {
		return "not found; run `jailoc proxy install`, or check `systemctl status " + proxyhost.SystemdServiceName + "`"
	}
	return "present (its DNS settings are set by the service and not checked)"
}

func dnsListenerStatus(ctx context.Context, d proxyHostDeps, dnsPort int) string {
	if d.runningProxy() == nil {
		return "DNS listener: the proxy is not running"
	}
	if err := d.probeDNS(ctx, dnsPort); err != nil {
		return fmt.Sprintf("DNS listener on 127.0.0.1:%d does not answer (%v)", dnsPort, err)
	}
	return fmt.Sprintf("DNS listener on 127.0.0.1:%d answers", dnsPort)
}

// warnProxyNameResolution warns on errw when the names of ws will not
// resolve: in resolver mode, a missing resolver file or a proxy without its
// DNS listener; otherwise a host name /etc/hosts lacks.
func warnProxyNameResolution(errw io.Writer, ws *workspace.Resolved) {
	d := currentProxyHostDeps
	st, err := proxyhost.ReadInstallState(proxyInstallStatePath())
	if err != nil || !st.ResolverFile && !st.DNSLink {
		warnMissingProxyHosts(errw, ws)
		return
	}
	warn := func(format string, a ...any) {
		_, _ = color.New(color.FgYellow).Fprintf(errw, "WARNING: "+format+"\n", a...)
	}
	if st.ResolverFile {
		if _, err := d.readFile(proxyhost.ResolverFilePath); errors.Is(err, os.ErrNotExist) {
			warn("%s is missing, so names under %s do not resolve; run `jailoc proxy install`", proxyhost.ResolverFilePath, proxyDomain)
		}
	}
	if running := d.runningProxy(); running != nil && running.DNSListen == "" {
		warn("the proxy has no DNS listener, so names under %s do not resolve via the resolver; see `jailoc proxy status`", proxyDomain)
	}
}
