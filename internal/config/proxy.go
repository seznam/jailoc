package config

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Guest ports of the desktop and proxy routes. They mirror the guest listener
// ports; config does not import the guest packages.
const (
	// DesktopRouteName is the proxy route name reserved for the desktop.
	DesktopRouteName = "desktop"
	// DesktopWebPort is the port of the desktop's web server that the desktop
	// route targets.
	DesktopWebPort = 6080
	// ChromeCDPPort is the guest loopback port of the Chrome DevTools Protocol
	// server of the desktop Chrome.
	ChromeCDPPort = 9222
	// ProxyRelayPort is the guest relay port that fronts every proxy route.
	ProxyRelayPort = 6081
)

// proxyLabelRe is a canonical DNS label: lowercase, 1-63 characters, no hyphen
// at either end.
var proxyLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidProxyLabel reports whether s is a canonical lowercase single DNS label.
func ValidProxyLabel(s string) bool { return proxyLabelRe.MatchString(s) }

// Default proxy listener ports. The HTTP port redirects to the HTTPS port. The
// DNS port is where the unprivileged proxy answers queries for the proxy zone
// on 127.0.0.1 (UDP and TCP).
const (
	DefaultProxyHTTPPort  = 80
	DefaultProxyHTTPSPort = 443
	DefaultProxyDNSPort   = 5399
)

// ProxyConfig is the top-level [proxy] table: the host ports the proxy
// listens on. An unset port uses its default (see Ports).
type ProxyConfig struct {
	HTTPPort  *int `toml:"http_port,omitempty"`
	HTTPSPort *int `toml:"https_port,omitempty"`
	DNSPort   *int `toml:"dns_port,omitempty"`
}

// ProxyPorts are the effective host ports of the proxy listeners.
type ProxyPorts struct {
	HTTP, HTTPS, DNS int
}

// Ports returns the configured ports with defaults for unset ones.
func (c ProxyConfig) Ports() ProxyPorts {
	return ProxyPorts{
		HTTP:  portOr(c.HTTPPort, DefaultProxyHTTPPort),
		HTTPS: portOr(c.HTTPSPort, DefaultProxyHTTPSPort),
		DNS:   portOr(c.DNSPort, DefaultProxyDNSPort),
	}
}

func portOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

// validate checks every configured port is 1-65535 and that the HTTP, HTTPS
// and DNS ports are pairwise distinct.
func (c ProxyConfig) validate() error {
	for _, f := range []struct {
		key string
		p   *int
	}{
		{"http_port", c.HTTPPort},
		{"https_port", c.HTTPSPort},
		{"dns_port", c.DNSPort},
	} {
		if f.p != nil && (*f.p < 1 || *f.p > 65535) {
			return fmt.Errorf("proxy: %s %d out of range 1-65535", f.key, *f.p)
		}
	}
	p := c.Ports()
	if p.HTTP == p.HTTPS {
		return fmt.Errorf("proxy: http_port and https_port must differ, both are %d", p.HTTP)
	}
	if p.DNS == p.HTTP || p.DNS == p.HTTPS {
		return fmt.Errorf("proxy: dns_port %d must differ from http_port %d and https_port %d", p.DNS, p.HTTP, p.HTTPS)
	}
	return nil
}

// ProxyDefaults is [defaults.proxy]: default proxy settings for all workspaces.
// Redirect (https_redirect), when unset, means true.
type ProxyDefaults struct {
	Auth     *bool `toml:"auth,omitempty"`
	Redirect *bool `toml:"https_redirect,omitempty"`
}

// Get returns d, or a zero ProxyDefaults when d is nil.
func (d *ProxyDefaults) Get() ProxyDefaults {
	if d == nil {
		return ProxyDefaults{}
	}
	return *d
}

// ProxyRoute is one entry in [workspaces.<name>.proxy]: an integer guest port
// (`app = 3000`) or a table (`app = { port = 3000, auth = true, https_redirect = false }`).
// Redirect (https_redirect), when unset, inherits; the final default is true.
type ProxyRoute struct {
	Port     int   `toml:"port"`
	Auth     *bool `toml:"auth,omitempty"`
	Redirect *bool `toml:"https_redirect,omitempty"`
}

// ProxyTable is [workspaces.<name>.proxy]: optional workspace-wide auth and
// redirect defaults (`auth = true/false`, `https_redirect = true/false`) and the
// named routes. Only a boolean value under https_redirect is the redirect
// default; a route named "redirect" is an ordinary route.
type ProxyTable struct {
	Auth     *bool                 `toml:"auth,omitempty"`
	Redirect *bool                 `toml:"https_redirect,omitempty"`
	Routes   map[string]ProxyRoute `toml:"routes,omitempty"`
}

// Get returns p, or a zero ProxyTable when p is nil.
func (p *ProxyTable) Get() ProxyTable {
	if p == nil {
		return ProxyTable{}
	}
	return *p
}

// ProxyMap constructs a ProxyTable from a name-to-port map with default auth.
func ProxyMap(m map[string]int) *ProxyTable {
	if len(m) == 0 {
		return nil
	}
	routes := make(map[string]ProxyRoute, len(m))
	for k, port := range m {
		routes[k] = ProxyRoute{Port: port}
	}
	return &ProxyTable{Routes: routes}
}

// marshalProxyRoute encodes a route as a bare port, or as an inline table when
// it overrides auth or redirect.
func marshalProxyRoute(r ProxyRoute) string {
	if r.Auth == nil && r.Redirect == nil {
		return strconv.Itoa(r.Port)
	}
	fields := []string{fmt.Sprintf("port = %d", r.Port)}
	if r.Auth != nil {
		fields = append(fields, fmt.Sprintf("auth = %t", *r.Auth))
	}
	if r.Redirect != nil {
		fields = append(fields, fmt.Sprintf("https_redirect = %t", *r.Redirect))
	}
	return "{ " + strings.Join(fields, ", ") + " }"
}

// MarshalTOML encodes the proxy table with route names directly under proxy so
// Encode, WriteRaw and ValidateCopy round-trip cleanly.
func (p ProxyTable) MarshalTOML() ([]byte, error) {
	var parts []string
	if p.Auth != nil {
		parts = append(parts, fmt.Sprintf("auth = %t", *p.Auth))
	}
	if p.Redirect != nil {
		parts = append(parts, fmt.Sprintf("https_redirect = %t", *p.Redirect))
	}
	names := make([]string, 0, len(p.Routes))
	for name := range p.Routes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r := p.Routes[name]
		key := strconv.Quote(name)
		if ValidProxyLabel(name) {
			key = name
		}
		parts = append(parts, key+" = "+marshalProxyRoute(r))
	}
	return []byte("{ " + strings.Join(parts, ", ") + " }"), nil
}

// UnmarshalTOML decodes a [workspaces.<name>.proxy] table containing optional
// `auth = bool`, `https_redirect = bool` and route entries (`<name> = 3000` or
// `<name> = { port = 3000, auth = true, https_redirect = false }`).
func (p *ProxyTable) UnmarshalTOML(v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("proxy must be a table, got %T", v)
	}
	p.Routes = make(map[string]ProxyRoute, len(m))
	for k, raw := range m {
		if k == "auth" {
			b, ok := raw.(bool)
			if !ok {
				return fmt.Errorf("proxy.auth must be a boolean, got %T", raw)
			}
			p.Auth = &b
			continue
		}
		// A non-boolean "https_redirect" decodes as a route of that name, which
		// validation rejects: underscores are not valid in a route label.
		if b, ok := raw.(bool); ok && k == "https_redirect" {
			p.Redirect = &b
			continue
		}
		switch val := raw.(type) {
		case int64:
			p.Routes[k] = ProxyRoute{Port: int(val)}
		case map[string]any:
			var route ProxyRoute
			var hasPort bool
			for field, fv := range val {
				switch field {
				case "port":
					port, ok := fv.(int64)
					if !ok {
						return fmt.Errorf("proxy.%s.port must be an integer, got %T", k, fv)
					}
					route.Port = int(port)
					hasPort = true
				case "auth":
					b, ok := fv.(bool)
					if !ok {
						return fmt.Errorf("proxy.%s.auth must be a boolean, got %T", k, fv)
					}
					route.Auth = &b
				case "https_redirect":
					b, ok := fv.(bool)
					if !ok {
						return fmt.Errorf("proxy.%s.https_redirect must be a boolean, got %T", k, fv)
					}
					route.Redirect = &b
				default:
					return fmt.Errorf("proxy.%s: unknown field %q (allowed: port, auth, https_redirect)", k, field)
				}
			}
			if !hasPort {
				return fmt.Errorf("proxy.%s: missing required field \"port\"", k)
			}
			p.Routes[k] = route
		default:
			return fmt.Errorf("proxy.%s must be a port number or { port = ..., auth = ..., https_redirect = ... }, got %T", k, raw)
		}
	}
	return nil
}

// reservedPort is a guest port the workspace config must not publish or
// forward, and the feature that owns it.
type reservedPort struct {
	port int
	use  string
}

// validateProxy checks the desktop and proxy settings of workspace name
// against its effective defaults, host_ports and ports. The proxy relay listens
// on guest port ProxyRelayPort in every workspace VM, whether or not it has
// routes; the desktop and Chrome ports are reserved only while they run.
func validateProxy(cfg *Config, name string, ws Workspace) error {
	desktop, chrome := ResolveDesktop(cfg.Defaults.DesktopSettings(), ws.DesktopSettings())
	hostGuest := map[int]bool{}
	for _, t := range MergeHostPorts(cfg.Defaults.HostPorts, ws.HostPorts) {
		hostGuest[t.Guest] = true
	}
	published := MergePorts(cfg.Defaults.Ports, ws.Ports)
	reserved := []reservedPort{{ProxyRelayPort, "the proxy relay"}}
	if desktop {
		reserved = append(reserved, reservedPort{DesktopWebPort, "the desktop"})
	}
	if chrome {
		reserved = append(reserved, reservedPort{ChromeCDPPort, "the desktop Chrome"})
	}
	for _, r := range reserved {
		if hostGuest[r.port] {
			return fmt.Errorf("workspace %q: host_ports guest port %d is reserved for %s", name, r.port, r.use)
		}
		if slices.ContainsFunc(published, func(f PortForward) bool { return f.Guest == r.port }) {
			return fmt.Errorf("workspace %q: ports must not publish guest port %d, reserved for %s", name, r.port, r.use)
		}
	}
	proxy := ws.Proxy.Get()
	hasRoutes := desktop || len(proxy.Routes) > 0

	routes := make([]string, 0, len(proxy.Routes))
	for route := range proxy.Routes {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	for _, route := range routes {
		port := proxy.Routes[route].Port
		switch {
		case route == DesktopRouteName:
			return fmt.Errorf("workspace %q: proxy route %q is reserved for the desktop", name, route)
		case !ValidProxyLabel(route):
			return fmt.Errorf("workspace %q: invalid proxy route name %q: must be a lowercase DNS label (1-63 characters of a-z, 0-9 and -, not starting or ending with -)", name, route)
		case port < 1 || port > 65535:
			return fmt.Errorf("workspace %q: proxy route %q: port %d out of range 1-65535", name, route, port)
		case port == ProxyRelayPort:
			return fmt.Errorf("workspace %q: proxy route %q: port %d is reserved for the proxy relay", name, route, port)
		case desktop && port == DesktopWebPort:
			return fmt.Errorf("workspace %q: proxy route %q: port %d is reserved for the desktop", name, route, port)
		case chrome && port == ChromeCDPPort:
			return fmt.Errorf("workspace %q: proxy route %q: port %d is reserved for the desktop Chrome", name, route, port)
		}
	}
	if !hasRoutes {
		return nil
	}
	if !ValidProxyLabel(name) {
		return fmt.Errorf("workspace %q: name must be a DNS label (1-63 characters of a-z, 0-9 and -, not starting or ending with -) when the desktop or proxy is used", name)
	}

	for _, route := range routes {
		if port := proxy.Routes[route].Port; hostGuest[port] {
			return fmt.Errorf("workspace %q: proxy route %q: port %d is also a host_ports guest port", name, route, port)
		}
	}
	for _, route := range routes {
		port := proxy.Routes[route].Port
		if slices.ContainsFunc(published, func(f PortForward) bool { return f.Guest == port }) {
			return fmt.Errorf("workspace %q: proxy route %q: port %d is also a ports guest port", name, route, port)
		}
	}
	return nil
}
