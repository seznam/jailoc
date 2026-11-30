//go:build darwin || linux

package proxyhost

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRenderResolverFile(t *testing.T) {
	t.Parallel()

	got := string(RenderResolverFile(5399))
	want := "# jailoc proxy resolver\nnameserver 127.0.0.1\nport 5399\n"
	if got != want {
		t.Fatalf("RenderResolverFile(5399) = %q, want %q", got, want)
	}
	if ResolverFilePath != "/etc/resolver/jailoc.local" {
		t.Errorf("ResolverFilePath = %q", ResolverFilePath)
	}
}

func TestIsJailocResolverFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   []byte
		want bool
	}{
		{"rendered", RenderResolverFile(6000), true},
		{"marker only", []byte("# jailoc proxy resolver"), true},
		{"marker with CRLF", []byte("# jailoc proxy resolver\r\nnameserver 127.0.0.1\r\n"), true},
		{"foreign resolver", []byte("nameserver 10.0.0.1\n"), false},
		{"marker not first", []byte("nameserver 127.0.0.1\n# jailoc proxy resolver\n"), false},
		{"marker as prefix of another comment", []byte("# jailoc proxy resolver of someone else\n"), false},
		{"leading blank line", []byte("\n# jailoc proxy resolver\n"), false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsJailocResolverFile(tt.in); got != tt.want {
				t.Errorf("IsJailocResolverFile(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestRenderSystemdUnitWithDNS(t *testing.T) {
	t.Parallel()

	const helper = "/usr/local/libexec/jailoc-listener-broker"
	dns := &SystemdDNS{Port: 5399, IPPath: "/usr/sbin/ip", ResolvectlPath: "/usr/bin/resolvectl"}

	t.Run("with DNS", func(t *testing.T) {
		t.Parallel()
		data, err := RenderSystemdUnitWithDNS(helper, 1000, 8080, 8443, dns)
		if err != nil {
			t.Fatalf("RenderSystemdUnitWithDNS: %v", err)
		}
		want := `[Unit]
Description=jailoc proxy listener broker
Wants=systemd-resolved.service
After=systemd-resolved.service

[Service]
Type=simple
ExecStartPre=/bin/sh -c 'if /usr/sbin/ip link show jailoc0 >/dev/null 2>&1; then /usr/sbin/ip -d link show jailoc0 2>/dev/null | grep -q "^    dummy " && /usr/sbin/ip -d link show jailoc0 2>/dev/null | grep -qx "    alias jailoc-proxy-dns" || { echo "jailoc0 exists and was not created by jailoc" >&2; exit 1; }; else /usr/sbin/ip link add jailoc0 type dummy && /usr/sbin/ip link set jailoc0 alias jailoc-proxy-dns; fi'
ExecStartPre=/usr/sbin/ip addr replace 169.254.53.53/32 dev jailoc0
ExecStartPre=/usr/sbin/ip link set jailoc0 up
ExecStartPre=/usr/bin/resolvectl default-route jailoc0 no
ExecStartPre=/usr/bin/resolvectl domain jailoc0 ~jailoc.local
ExecStartPre=/usr/bin/resolvectl dns jailoc0 127.0.0.1:5399
ExecStart=/usr/local/libexec/jailoc-listener-broker --uid 1000 --http-port 8080 --https-port 8443
ExecStopPost=/bin/sh -c 'if /usr/sbin/ip link show jailoc0 >/dev/null 2>&1; then if /usr/sbin/ip -d link show jailoc0 2>/dev/null | grep -q "^    dummy " && /usr/sbin/ip -d link show jailoc0 2>/dev/null | grep -qx "    alias jailoc-proxy-dns"; then /usr/sbin/ip link del jailoc0; fi; elif /usr/sbin/ip link show jailoc0 2>&1 | grep -q "does not exist"; then :; else echo "jailoc: cannot tell whether the DNS link exists; leaving it" >&2; exit 1; fi'
Restart=always
RestartSec=1

[Install]
WantedBy=multi-user.target
`
		if string(data) != want {
			t.Errorf("unit =\n%s\nwant\n%s", data, want)
		}
	})

	t.Run("nil DNS equals RenderSystemdUnit with ports", func(t *testing.T) {
		t.Parallel()
		got, err := RenderSystemdUnitWithDNS(helper, 1000, 8080, 8443, nil)
		if err != nil {
			t.Fatalf("RenderSystemdUnitWithDNS: %v", err)
		}
		want, err := RenderSystemdUnit(helper, 1000, 8080, 8443)
		if err != nil {
			t.Fatalf("RenderSystemdUnit: %v", err)
		}
		if string(got) != string(want) {
			t.Errorf("nil-DNS unit differs:\n%s\nvs\n%s", got, want)
		}
		if strings.Contains(string(got), "jailoc0") || strings.Contains(string(got), "resolved") {
			t.Errorf("nil-DNS unit mentions the link:\n%s", got)
		}
	})

	t.Run("ExecStart is unchanged by DNS", func(t *testing.T) {
		t.Parallel()
		withDNS, err := RenderSystemdUnitWithDNS(helper, 1000, 80, 443, dns)
		if err != nil {
			t.Fatalf("RenderSystemdUnitWithDNS: %v", err)
		}
		plain, err := RenderSystemdUnit(helper, 1000, 80, 443)
		if err != nil {
			t.Fatalf("RenderSystemdUnit: %v", err)
		}
		execStart := func(unit []byte) string {
			for _, l := range strings.Split(string(unit), "\n") {
				if strings.HasPrefix(l, "ExecStart=") {
					return l
				}
			}
			return ""
		}
		if execStart(withDNS) == "" || execStart(withDNS) != execStart(plain) {
			t.Errorf("ExecStart = %q, want %q", execStart(withDNS), execStart(plain))
		}
	})

	t.Run("invalid inputs", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name              string
			helper            string
			uid               uint32
			httpPort, tlsPort int
			dns               *SystemdDNS
		}{
			{"ports equal", helper, 1000, 8080, 8080, dns},
			{"uid zero", helper, 0, 8080, 8443, dns},
			{"relative helper", "helper", 1000, 8080, 8443, dns},
			{"dns port zero", helper, 1000, 8080, 8443, &SystemdDNS{Port: 0, IPPath: "/usr/sbin/ip", ResolvectlPath: "/usr/bin/resolvectl"}},
			{"dns port high", helper, 1000, 8080, 8443, &SystemdDNS{Port: 65536, IPPath: "/usr/sbin/ip", ResolvectlPath: "/usr/bin/resolvectl"}},
			{"relative ip", helper, 1000, 8080, 8443, &SystemdDNS{Port: 5399, IPPath: "ip", ResolvectlPath: "/usr/bin/resolvectl"}},
			{"relative resolvectl", helper, 1000, 8080, 8443, &SystemdDNS{Port: 5399, IPPath: "/usr/sbin/ip", ResolvectlPath: ""}},
			{"ip path with space", helper, 1000, 8080, 8443, &SystemdDNS{Port: 5399, IPPath: "/usr/sbin/i p", ResolvectlPath: "/usr/bin/resolvectl"}},
			{"resolvectl path with specifier", helper, 1000, 8080, 8443, &SystemdDNS{Port: 5399, IPPath: "/usr/sbin/ip", ResolvectlPath: "/usr/bin/%resolvectl"}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				if data, err := RenderSystemdUnitWithDNS(tt.helper, tt.uid, tt.httpPort, tt.tlsPort, tt.dns); err == nil {
					t.Fatalf("RenderSystemdUnitWithDNS succeeded:\n%s", data)
				}
			})
		}
	})
}

func TestInstallStateDNSFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	path := t.TempDir() + "/state.json"
	in := InstallState{ResolverFile: true, DNSLink: true, DNSPort: 5399}
	if err := WriteInstallState(path, in); err != nil {
		t.Fatalf("WriteInstallState: %v", err)
	}
	got, err := ReadInstallState(path)
	if err != nil {
		t.Fatalf("ReadInstallState: %v", err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Errorf("round trip = %+v", got)
	}

	raw, err := json.Marshal(InstallState{})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, key := range []string{"resolver_file", "dns_link", "dns_port"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("zero state encodes %q: %s", key, raw)
		}
	}
	raw, err = json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, key := range []string{`"resolver_file":true`, `"dns_link":true`, `"dns_port":5399`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("state JSON %s lacks %s", raw, key)
		}
	}
}

func TestInstallStateHasAnythingDNS(t *testing.T) {
	t.Parallel()

	for name, st := range map[string]InstallState{
		"resolver file": {ResolverFile: true},
		"dns link":      {DNSLink: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !st.HasAnything() {
				t.Errorf("%+v.HasAnything() = false", st)
			}
		})
	}
	if (InstallState{DNSPort: 5399}).HasAnything() {
		t.Error("a DNS port alone records nothing to revert")
	}
}
