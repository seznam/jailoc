//go:build darwin || linux

package cmd

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/config"
	"golang.org/x/net/dns/dnsmessage"
)

// freeDNSPort returns a port that was free for both UDP and TCP on loopback a
// moment ago and differs from avoid.
func freeDNSPort(t *testing.T, avoid ...int) int {
	t.Helper()
	for range 50 {
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := pc.LocalAddr().(*net.UDPAddr).Port
		ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		_ = pc.Close()
		if err != nil {
			continue
		}
		_ = ln.Close()
		if !slices.Contains(avoid, port) {
			return port
		}
	}
	t.Fatal("no loopback port free for both UDP and TCP")
	return 0
}

// dnsQueryUDP asks the DNS listener on addr for the A records of name over UDP.
func dnsQueryUDP(t *testing.T, addr, name string) dnsmessage.Message {
	t.Helper()
	packed := packDNSQuery(t, name, dnsmessage.TypeA)
	conn, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(packed); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("UDP query %s: %v", name, err)
	}
	return unpackDNS(t, buf[:n])
}

// dnsQueryTCP asks the DNS listener on addr for the AAAA records of name over
// TCP, with the two-byte length prefix.
func dnsQueryTCP(t *testing.T, addr, name string) dnsmessage.Message {
	t.Helper()
	packed := packDNSQuery(t, name, dnsmessage.TypeAAAA)
	conn, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	framed := binary.BigEndian.AppendUint16(nil, uint16(len(packed))) //nolint:gosec // G115: a query is far below 64 KiB
	if _, err := conn.Write(append(framed, packed...)); err != nil {
		t.Fatal(err)
	}
	var size [2]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		t.Fatalf("TCP query %s: %v", name, err)
	}
	resp := make([]byte, binary.BigEndian.Uint16(size[:]))
	if _, err := io.ReadFull(conn, resp); err != nil {
		t.Fatalf("TCP query %s: %v", name, err)
	}
	return unpackDNS(t, resp)
}

func packDNSQuery(t *testing.T, name string, typ dnsmessage.Type) []byte {
	t.Helper()
	nm, err := dnsmessage.NewName(name + ".")
	if err != nil {
		t.Fatal(err)
	}
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 0x4a41, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: nm, Type: typ, Class: dnsmessage.ClassINET}},
	}
	packed, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return packed
}

func unpackDNS(t *testing.T, b []byte) dnsmessage.Message {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(b); err != nil {
		t.Fatalf("unpack DNS response: %v", err)
	}
	return m
}

// wantDNSAnswer checks the response answers with exactly the loopback address
// of the question's type.
func wantDNSAnswer(t *testing.T, m dnsmessage.Message, want string) {
	t.Helper()
	if m.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 1 {
		t.Fatalf("response = rcode %v with %d answer(s), want one %s record", m.RCode, len(m.Answers), want)
	}
	var got string
	switch body := m.Answers[0].Body.(type) {
	case *dnsmessage.AResource:
		got = net.IP(body.A[:]).String()
	case *dnsmessage.AAAAResource:
		got = net.IP(body.AAAA[:]).String()
	}
	if got != want {
		t.Errorf("answer = %s, want %s", got, want)
	}
}

func dnsProxyConfig(httpPort, dnsPort int) string {
	return fmt.Sprintf("[proxy]\nhttp_port = %d\ndns_port = %d\n\n[workspaces.e2e.proxy]\napp = { port = 3000, auth = true }\n", httpPort, dnsPort)
}

func TestProxyRunServesDNSOnDNSPort(t *testing.T) {
	httpPort := freeLoopbackPort(t)
	dnsPort := freeDNSPort(t, httpPort)
	dnsAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(dnsPort))
	run, _ := startProxyRunFor(t, http.NotFoundHandler(), dnsProxyConfig(httpPort, dnsPort), "app.e2e.jailoc.local", relayGuest(3000))

	assertContains(t, run.out.String(), "DNS listening on "+dnsAddr+" (UDP and TCP, loopback only; answers names under jailoc.local)")

	// Every name under the zone, including one no route has, resolves.
	wantDNSAnswer(t, dnsQueryUDP(t, dnsAddr, "app.e2e.jailoc.local"), "127.0.0.1")
	wantDNSAnswer(t, dnsQueryUDP(t, dnsAddr, "never-configured.other.jailoc.local"), "127.0.0.1")
	wantDNSAnswer(t, dnsQueryTCP(t, dnsAddr, "app.e2e.jailoc.local"), "::1")
	if m := dnsQueryUDP(t, dnsAddr, "example.com"); m.RCode != dnsmessage.RCodeRefused {
		t.Errorf("a name outside the zone got rcode %v, want REFUSED", m.RCode)
	}
	if err := probeProxyDNS(t.Context(), dnsPort); err != nil {
		t.Errorf("probeProxyDNS: %v", err)
	}

	st, err := readProxyState()
	if err != nil {
		t.Fatal(err)
	}
	if st.DNSPort != dnsPort || st.DNSListen != dnsAddr {
		t.Errorf("state DNS = %d %q, want %d %q", st.DNSPort, st.DNSListen, dnsPort, dnsAddr)
	}
	var status strings.Builder
	printSyncedProxy(&status, *st, nil, nil)
	assertContains(t, status.String(), "DNS running on "+dnsAddr)

	// The DNS listener ends with the proxy and frees its port.
	run.cancel()
	<-run.done
	pc, err := net.ListenPacket("udp4", dnsAddr)
	if err != nil {
		t.Fatalf("the DNS port is still bound after the proxy stopped: %v", err)
	}
	_ = pc.Close()
	ln, err := net.Listen("tcp4", dnsAddr)
	if err != nil {
		t.Fatalf("the DNS TCP port is still bound after the proxy stopped: %v", err)
	}
	_ = ln.Close()
}

func TestProxyRunWithoutDNSPortKeepsServing(t *testing.T) {
	for _, tc := range []struct {
		name string
		// occupy binds the port the proxy wants for DNS.
		occupy func(t *testing.T, addr string) (release func())
	}{
		{"UDP port taken", func(t *testing.T, addr string) func() {
			pc, err := net.ListenPacket("udp4", addr)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = pc.Close() }
		}},
		{"TCP port taken", func(t *testing.T, addr string) func() {
			ln, err := net.Listen("tcp4", addr)
			if err != nil {
				t.Fatal(err)
			}
			return func() { _ = ln.Close() }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpPort := freeLoopbackPort(t)
			dnsPort := freeDNSPort(t, httpPort)
			dnsAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(dnsPort))
			release := tc.occupy(t, dnsAddr)
			defer release()

			run, _ := startProxyRunFor(t, http.NotFoundHandler(), dnsProxyConfig(httpPort, dnsPort), "app.e2e.jailoc.local", relayGuest(3000))

			warning := run.errOut.String()
			for _, want := range []string{"WARNING: could not start the DNS listener on 127.0.0.1:" + strconv.Itoa(dnsPort), "will not resolve via the resolver", "`jailoc proxy status`"} {
				assertContains(t, warning, want)
			}
			if strings.Contains(run.out.String(), "DNS listening") {
				t.Errorf("the banner claims a DNS listener:\n%s", run.out.String())
			}
			// The routes still work.
			res, err := run.client.Get("https://app.e2e.jailoc.local/")
			if err != nil {
				t.Fatalf("the proxy does not serve without DNS: %v", err)
			}
			_ = res.Body.Close()

			st, err := readProxyState()
			if err != nil {
				t.Fatal(err)
			}
			if st.DNSPort != dnsPort || st.DNSListen != "" {
				t.Errorf("state DNS = %d %q, want the configured port and no listener", st.DNSPort, st.DNSListen)
			}
			var status strings.Builder
			printSyncedProxy(&status, *st, nil, nil)
			assertContains(t, status.String(), fmt.Sprintf("DNS not running: the proxy could not bind 127.0.0.1:%d", dnsPort))
			if got := st.portChanges(config.ProxyPorts{HTTP: httpPort, HTTPS: config.DefaultProxyHTTPSPort, DNS: dnsPort}); len(got) != 0 {
				t.Errorf("a proxy without DNS wants a restart on every sync: %v", got)
			}
		})
	}
}

func TestProxyDNSBindFailureLeavesNoListener(t *testing.T) {
	dnsPort := freeDNSPort(t)
	ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(dnsPort)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	d, err := startProxyDNS(t.Context(), dnsPort, io.Discard)
	if err == nil {
		t.Fatal("startProxyDNS succeeded with the TCP port taken")
	}
	if d != nil {
		t.Errorf("startProxyDNS returned a listener with its error: %+v", d)
	}
	// The UDP socket bound first is released again.
	pc, err := net.ListenPacket("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(dnsPort)))
	if err != nil {
		t.Fatalf("the UDP port stayed bound after the TCP bind failed: %v", err)
	}
	_ = pc.Close()
}

func TestProxyDNSBindWarningNamesPortAndRemedy(t *testing.T) {
	t.Parallel()
	got := proxyDNSBindWarning(5399, fmt.Errorf("listen on 127.0.0.1:5399 (UDP): %w", syscall.EADDRINUSE))
	for _, want := range []string{"127.0.0.1:5399", "port 5399 is in use", "jailoc.local", "dns_port", "`jailoc proxy status`"} {
		assertContains(t, got, want)
	}
	if strings.Count(got, "\n") != 1 || !strings.HasSuffix(got, "\n") {
		t.Errorf("want exactly one warning line, got %q", got)
	}
}

func TestProxyStateRecordsDNSPorts(t *testing.T) {
	t.Parallel()
	m := &proxyManager{ports: config.ProxyPorts{HTTP: 80, HTTPS: 443, DNS: 5399}, dnsListen: "127.0.0.1:5399", instances: map[string]*proxyInstance{}}
	st := m.stateLocked()
	if st.DNSPort != 5399 || st.DNSListen != "127.0.0.1:5399" {
		t.Errorf("state DNS = %d %q", st.DNSPort, st.DNSListen)
	}
	var buf bytes.Buffer
	printProxyBannerWithCA(&buf, proxyEndpoints{httpsAddr: &net.TCPAddr{Port: 443}, httpAddr: &net.TCPAddr{Port: 80}, httpPort: 80, httpsPort: 443, dnsAddr: "127.0.0.1:5399"}, "", nil, nil)
	assertContains(t, buf.String(), "DNS listening on 127.0.0.1:5399")
}
