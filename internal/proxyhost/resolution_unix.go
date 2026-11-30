//go:build darwin || linux

package proxyhost

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	resolvConfPath   = "/etc/resolv.conf"
	nsswitchConfPath = "/etc/nsswitch.conf"
	resolvedStubAddr = "127.0.0.53"
)

// LinuxResolution says whether wildcard resolution of ProxyZone through the
// dummy link works on this Linux host and, when it does not, why the caller
// should fall back to /etc/hosts entries.
type LinuxResolution struct {
	Resolved bool
	Reason   string
}

// DetectLinuxResolution decides whether a systemd-resolved link can route
// ProxyZone for ordinary applications. resolvedActive reports whether the
// systemd-resolved service runs. Applications must reach resolved, either
// because /etc/resolv.conf names its stub (127.0.0.53) or because nsswitch
// hosts uses the resolve module, and no mdns_minimal [NOTFOUND=return] entry
// may come first: it answers every .local name itself and never lets the
// lookup reach DNS.
func DetectLinuxResolution(readFile func(string) ([]byte, error), resolvedActive bool) LinuxResolution {
	if readFile == nil {
		return LinuxResolution{Reason: "cannot inspect the resolver configuration"}
	}
	if !resolvedActive {
		return LinuxResolution{Reason: "systemd-resolved is not active"}
	}
	hosts, haveHosts := nsswitchHosts(readFile)
	viaStub := resolvConfUsesStub(readFile)
	viaNSS := haveHosts && hostsUseResolve(hosts)
	if !viaStub && !viaNSS {
		return LinuxResolution{Reason: fmt.Sprintf("applications do not use systemd-resolved: %s has no nameserver %s and the %s hosts line has no resolve", resolvConfPath, resolvedStubAddr, nsswitchConfPath)}
	}
	if haveHosts && mdnsAnswersFirst(hosts) {
		return LinuxResolution{Reason: fmt.Sprintf("the %s hosts line sends .local names to mdns_minimal [NOTFOUND=return] before DNS, so a *.%s query would never reach systemd-resolved", nsswitchConfPath, ProxyZone)}
	}
	return LinuxResolution{Resolved: true, Reason: "systemd-resolved is active and applications use it"}
}

func resolvConfUsesStub(readFile func(string) ([]byte, error)) bool {
	data, err := readFile(resolvConfPath)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "nameserver" && f[1] == resolvedStubAddr {
			return true
		}
	}
	return false
}

// nsswitchHosts returns the sources of the hosts line of nsswitch.conf, if
// the file has one.
func nsswitchHosts(readFile func(string) ([]byte, error)) ([]string, bool) {
	data, err := readFile(nsswitchConfPath)
	if err != nil {
		return nil, false
	}
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		db, rest, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(db) == "hosts" {
			return nsswitchTokens(rest), true
		}
	}
	return nil, false
}

// nsswitchTokens splits a database line into sources and action lists,
// keeping a bracketed action list such as "[UNAVAIL=continue NOTFOUND=return]"
// as one token.
func nsswitchTokens(s string) []string {
	var out []string
	var action []string
	for _, f := range strings.Fields(s) {
		switch {
		case action != nil:
			action = append(action, f)
		case strings.HasPrefix(f, "["):
			action = []string{f}
		default:
			out = append(out, f)
			continue
		}
		if strings.HasSuffix(f, "]") {
			out = append(out, strings.Join(action, " "))
			action = nil
		}
	}
	if action != nil {
		out = append(out, strings.Join(action, " "))
	}
	return out
}

func hostsUseResolve(sources []string) bool {
	for _, s := range sources {
		if s == "resolve" {
			return true
		}
	}
	return false
}

// mdnsAnswersFirst reports whether an mdns_minimal source that returns on
// NOTFOUND precedes the first dns or resolve source.
func mdnsAnswersFirst(sources []string) bool {
	for i, s := range sources {
		switch s {
		case "dns", "resolve":
			return false
		case "mdns_minimal", "mdns4_minimal":
			if i+1 < len(sources) && returnsOnNotFound(sources[i+1]) {
				return true
			}
		}
	}
	return false
}

// returnsOnNotFound reports whether action is an nsswitch action list that
// stops the lookup when the previous source answers "not found".
func returnsOnNotFound(action string) bool {
	a := strings.ToLower(action)
	if !strings.HasPrefix(a, "[") {
		return false
	}
	for _, item := range strings.Fields(strings.Trim(a, "[]")) {
		if item == "notfound=return" {
			return true
		}
	}
	return false
}

// FindTool returns the first of the absolute candidate paths that is a
// regular executable file, so that a root-run unit names the exact binary
// instead of relying on PATH.
func FindTool(name string, candidates ...string) (string, error) {
	for _, c := range candidates {
		if !filepath.IsAbs(c) {
			continue
		}
		fi, err := os.Stat(c)
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return c, nil
		}
	}
	return "", fmt.Errorf("find %s: no executable file at %s", name, strings.Join(candidates, ", "))
}
