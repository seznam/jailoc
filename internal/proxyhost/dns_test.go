package proxyhost

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const dnsTestTimeout = 5 * time.Second

type dnsTestServer struct {
	udp    *net.UDPAddr
	tcp    *net.TCPAddr
	cancel context.CancelFunc
	done   chan error
	pc     net.PacketConn
	ln     net.Listener
}

func startDNSTestServer(t *testing.T) *dnsTestServer {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen UDP: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = pc.Close() //nolint:errcheck // test cleanup after a failed setup
		t.Fatalf("listen TCP: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := &dnsTestServer{
		udp:    pc.LocalAddr().(*net.UDPAddr),
		tcp:    ln.Addr().(*net.TCPAddr),
		cancel: cancel,
		done:   make(chan error, 1),
		pc:     pc,
		ln:     ln,
	}
	go func() { s.done <- ServeDNS(ctx, pc, ln, ProxyZone) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-s.done:
			if err != nil {
				t.Errorf("ServeDNS: %v", err)
			}
		case <-time.After(dnsTestTimeout):
			t.Error("ServeDNS did not return after cancel")
		}
	})
	return s
}

func dnsTestQuery(t *testing.T, id uint16, name string, typ dnsmessage.Type, edns bool) []byte {
	t.Helper()
	n, err := dnsmessage.NewName(name)
	if err != nil {
		t.Fatalf("NewName(%q): %v", name, err)
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: id, RecursionDesired: true})
	if err := b.StartQuestions(); err != nil {
		t.Fatalf("StartQuestions: %v", err)
	}
	if err := b.Question(dnsmessage.Question{Name: n, Type: typ, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatalf("Question: %v", err)
	}
	if edns {
		if err := b.StartAdditionals(); err != nil {
			t.Fatalf("StartAdditionals: %v", err)
		}
		var opt dnsmessage.ResourceHeader
		if err := opt.SetEDNS0(1232, dnsmessage.RCodeSuccess, false); err != nil {
			t.Fatalf("SetEDNS0: %v", err)
		}
		if err := b.OPTResource(opt, dnsmessage.OPTResource{}); err != nil {
			t.Fatalf("OPTResource: %v", err)
		}
	}
	msg, err := b.Finish()
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return msg
}

func exchangeUDP(t *testing.T, s *dnsTestServer, req []byte) []byte {
	t.Helper()
	c, err := net.DialUDP("udp", nil, s.udp)
	if err != nil {
		t.Fatalf("dial UDP: %v", err)
	}
	defer c.Close() //nolint:errcheck // test connection
	if err := c.SetDeadline(time.Now().Add(dnsTestTimeout)); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	if _, err := c.Write(req); err != nil {
		t.Fatalf("write UDP: %v", err)
	}
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("read UDP: %v", err)
	}
	return buf[:n]
}

func exchangeTCP(t *testing.T, s *dnsTestServer, req []byte) []byte {
	t.Helper()
	c, err := net.DialTCP("tcp", nil, s.tcp)
	if err != nil {
		t.Fatalf("dial TCP: %v", err)
	}
	defer c.Close() //nolint:errcheck // test connection
	return exchangeTCPConn(t, c, req)
}

func exchangeTCPConn(t *testing.T, c net.Conn, req []byte) []byte {
	t.Helper()
	if err := c.SetDeadline(time.Now().Add(dnsTestTimeout)); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	framed := binary.BigEndian.AppendUint16(nil, uint16(len(req))) //nolint:gosec // test queries are far below 64 KiB.
	if _, err := c.Write(append(framed, req...)); err != nil {
		t.Fatalf("write TCP: %v", err)
	}
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		t.Fatalf("read TCP length: %v", err)
	}
	resp := make([]byte, binary.BigEndian.Uint16(hdr[:]))
	if _, err := io.ReadFull(c, resp); err != nil {
		t.Fatalf("read TCP message: %v", err)
	}
	return resp
}

func TestServeDNSAnswers(t *testing.T) {
	t.Parallel()
	s := startDNSTestServer(t)

	tests := []struct {
		name        string
		qname       string
		qtype       dnsmessage.Type
		wantRCode   dnsmessage.RCode
		wantAuth    bool
		wantAnswers int
	}{
		{"A apex", "jailoc.local.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, true, 1},
		{"A subdomain", "app.ws.jailoc.local.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, true, 1},
		{"A mixed case", "App.WS.JaIloC.Local.", dnsmessage.TypeA, dnsmessage.RCodeSuccess, true, 1},
		{"AAAA apex", "jailoc.local.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, true, 1},
		{"AAAA subdomain", "deep.sub.jailoc.local.", dnsmessage.TypeAAAA, dnsmessage.RCodeSuccess, true, 1},
		{"HTTPS NODATA", "app.jailoc.local.", dnsmessage.Type(65), dnsmessage.RCodeSuccess, true, 0},
		{"SVCB NODATA", "app.jailoc.local.", dnsmessage.Type(64), dnsmessage.RCodeSuccess, true, 0},
		{"HTTPS NODATA apex", "jailoc.local.", dnsmessage.Type(65), dnsmessage.RCodeSuccess, true, 0},
		{"TXT NODATA", "app.jailoc.local.", dnsmessage.TypeTXT, dnsmessage.RCodeSuccess, true, 0},
		{"ANY NODATA", "app.jailoc.local.", dnsmessage.TypeALL, dnsmessage.RCodeSuccess, true, 0},
		{"out of zone", "example.com.", dnsmessage.TypeA, dnsmessage.RCodeRefused, false, 0},
		{"out of zone HTTPS", "example.com.", dnsmessage.Type(65), dnsmessage.RCodeRefused, false, 0},
		{"suffix lookalike", "notjailoc.local.", dnsmessage.TypeA, dnsmessage.RCodeRefused, false, 0},
		{"parent zone", "local.", dnsmessage.TypeA, dnsmessage.RCodeRefused, false, 0},
		{"zone as subdomain elsewhere", "jailoc.local.example.com.", dnsmessage.TypeA, dnsmessage.RCodeRefused, false, 0},
	}
	transports := []struct {
		name     string
		exchange func(*testing.T, *dnsTestServer, []byte) []byte
	}{{"udp", exchangeUDP}, {"tcp", exchangeTCP}}

	for _, tr := range transports {
		for _, tt := range tests {
			t.Run(tr.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				resp := tr.exchange(t, s, dnsTestQuery(t, 0x1234, tt.qname, tt.qtype, false))
				var m dnsmessage.Message
				if err := m.Unpack(resp); err != nil {
					t.Fatalf("unpack: %v", err)
				}
				if m.ID != 0x1234 || !m.Response || !m.RecursionDesired || m.RecursionAvailable {
					t.Errorf("header = %+v", m.Header)
				}
				if m.RCode != tt.wantRCode {
					t.Errorf("rcode = %v, want %v", m.RCode, tt.wantRCode)
				}
				if m.Authoritative != tt.wantAuth {
					t.Errorf("authoritative = %v, want %v", m.Authoritative, tt.wantAuth)
				}
				if len(m.Answers) != tt.wantAnswers {
					t.Fatalf("answers = %d, want %d", len(m.Answers), tt.wantAnswers)
				}
				if len(m.Questions) != 1 || m.Questions[0].Name.String() != tt.qname || m.Questions[0].Type != tt.qtype {
					t.Errorf("question = %+v, want %s type %v echoed", m.Questions, tt.qname, tt.qtype)
				}
				if len(m.Authorities) != 0 || len(m.Additionals) != 0 {
					t.Errorf("unexpected authority/additional sections: %+v %+v", m.Authorities, m.Additionals)
				}
				for _, a := range m.Answers {
					if a.Header.TTL != dnsTTL || a.Header.Class != dnsmessage.ClassINET || a.Header.Name.String() != tt.qname {
						t.Errorf("answer header = %+v", a.Header)
					}
					switch body := a.Body.(type) {
					case *dnsmessage.AResource:
						if netip.AddrFrom4(body.A) != netip.MustParseAddr("127.0.0.1") || tt.qtype != dnsmessage.TypeA {
							t.Errorf("A answer = %v for type %v", body.A, tt.qtype)
						}
					case *dnsmessage.AAAAResource:
						if netip.AddrFrom16(body.AAAA) != netip.IPv6Loopback() || tt.qtype != dnsmessage.TypeAAAA {
							t.Errorf("AAAA answer = %v for type %v", body.AAAA, tt.qtype)
						}
					default:
						t.Errorf("answer body = %T", a.Body)
					}
				}
			})
		}
	}
}

func TestServeDNSEDNS(t *testing.T) {
	t.Parallel()
	s := startDNSTestServer(t)
	resp := exchangeUDP(t, s, dnsTestQuery(t, 7, "app.jailoc.local.", dnsmessage.Type(65), true))
	var m dnsmessage.Message
	if err := m.Unpack(resp); err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if m.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 0 {
		t.Errorf("rcode = %v, answers = %d, want NOERROR with none", m.RCode, len(m.Answers))
	}
	if len(m.Additionals) != 1 || m.Additionals[0].Header.Type != dnsmessage.TypeOPT {
		t.Errorf("additionals = %+v, want one OPT", m.Additionals)
	}
}

func TestServeDNSResolver(t *testing.T) {
	t.Parallel()
	s := startDNSTestServer(t)

	dialers := map[string]func(ctx context.Context) (net.Conn, error){
		"udp": func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp", s.udp.String())
		},
		// A stream conn makes the Go resolver use TCP framing.
		"tcp": func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", s.tcp.String())
		},
	}
	for name, dial := range dialers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := &net.Resolver{
				PreferGo: true,
				Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return dial(ctx)
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), dnsTestTimeout)
			defer cancel()

			for _, host := range []string{"jailoc.local.", "myapp.ws.jailoc.local.", "MyApp.JAILOC.local."} {
				v4, err := r.LookupNetIP(ctx, "ip4", host)
				if err != nil || !slices.Equal(v4, []netip.Addr{netip.MustParseAddr("127.0.0.1")}) {
					t.Errorf("LookupNetIP(ip4, %q) = %v, %v", host, v4, err)
				}
				v6, err := r.LookupNetIP(ctx, "ip6", host)
				if err != nil || !slices.Equal(v6, []netip.Addr{netip.IPv6Loopback()}) {
					t.Errorf("LookupNetIP(ip6, %q) = %v, %v", host, v6, err)
				}
			}
			if addrs, err := r.LookupNetIP(ctx, "ip", "example.com."); err == nil {
				t.Errorf("out-of-zone lookup = %v, want an error", addrs)
			}
		})
	}
}

func TestServeDNSIgnoresMalformed(t *testing.T) {
	t.Parallel()
	s := startDNSTestServer(t)

	valid := dnsTestQuery(t, 9, "app.jailoc.local.", dnsmessage.TypeA, false)
	response := slices.Clone(valid)
	response[2] |= 0x80 // QR: a response, not a query
	garbage := [][]byte{
		{},
		{0x00},
		[]byte("not a dns message at all"),
		valid[:len(valid)-3],
		response,
	}

	c, err := net.DialUDP("udp", nil, s.udp)
	if err != nil {
		t.Fatalf("dial UDP: %v", err)
	}
	defer c.Close() //nolint:errcheck // test connection
	for _, g := range garbage {
		if _, err := c.Write(g); err != nil {
			t.Fatalf("write garbage: %v", err)
		}
	}
	if err := c.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	if n, err := c.Read(make([]byte, 512)); err == nil {
		t.Fatalf("got a %d-byte reply to garbage, want silence", n)
	} else if ne, ok := errors.AsType[net.Error](err); !ok || !ne.Timeout() {
		t.Fatalf("read error = %v, want a timeout", err)
	}

	// The server still answers afterwards, on both transports.
	for name, resp := range map[string][]byte{"udp": exchangeUDP(t, s, valid), "tcp": exchangeTCP(t, s, valid)} {
		var m dnsmessage.Message
		if err := m.Unpack(resp); err != nil || len(m.Answers) != 1 {
			t.Errorf("%s: after garbage reply = %+v, %v", name, m, err)
		}
	}
}

func TestServeDNSTCPLimits(t *testing.T) {
	t.Parallel()
	s := startDNSTestServer(t)

	t.Run("oversize length closes the connection", func(t *testing.T) {
		t.Parallel()
		c, err := net.DialTCP("tcp", nil, s.tcp)
		if err != nil {
			t.Fatalf("dial TCP: %v", err)
		}
		defer c.Close() //nolint:errcheck // test connection
		if err := c.SetDeadline(time.Now().Add(dnsTestTimeout)); err != nil {
			t.Fatalf("deadline: %v", err)
		}
		if _, err := c.Write(binary.BigEndian.AppendUint16(nil, dnsMaxTCPMessage+1)); err != nil {
			t.Fatalf("write length: %v", err)
		}
		if n, err := c.Read(make([]byte, 16)); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("read = %d, %v, want EOF", n, err)
		}
	})

	t.Run("zero length closes the connection", func(t *testing.T) {
		t.Parallel()
		c, err := net.DialTCP("tcp", nil, s.tcp)
		if err != nil {
			t.Fatalf("dial TCP: %v", err)
		}
		defer c.Close() //nolint:errcheck // test connection
		if err := c.SetDeadline(time.Now().Add(dnsTestTimeout)); err != nil {
			t.Fatalf("deadline: %v", err)
		}
		if _, err := c.Write([]byte{0, 0}); err != nil {
			t.Fatalf("write length: %v", err)
		}
		if n, err := c.Read(make([]byte, 16)); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("read = %d, %v, want EOF", n, err)
		}
	})

	t.Run("malformed message is skipped and the connection stays usable", func(t *testing.T) {
		t.Parallel()
		c, err := net.DialTCP("tcp", nil, s.tcp)
		if err != nil {
			t.Fatalf("dial TCP: %v", err)
		}
		defer c.Close() //nolint:errcheck // test connection
		junk := binary.BigEndian.AppendUint16(nil, 5)
		if _, err := c.Write(append(junk, "hello"...)); err != nil {
			t.Fatalf("write junk: %v", err)
		}
		for i := range 2 {
			resp := exchangeTCPConn(t, c, dnsTestQuery(t, uint16(i), "a.jailoc.local.", dnsmessage.TypeA, false))
			var m dnsmessage.Message
			if err := m.Unpack(resp); err != nil || m.ID != uint16(i) || len(m.Answers) != 1 {
				t.Fatalf("query %d: reply = %+v, %v", i, m, err)
			}
		}
	})
}

func TestServeDNSShutdown(t *testing.T) {
	t.Parallel()
	s := startDNSTestServer(t)

	// An open, idle TCP connection must not hold shutdown up.
	idle, err := net.DialTCP("tcp", nil, s.tcp)
	if err != nil {
		t.Fatalf("dial TCP: %v", err)
	}
	defer idle.Close() //nolint:errcheck // test connection
	exchangeTCPConn(t, idle, dnsTestQuery(t, 1, "a.jailoc.local.", dnsmessage.TypeA, false))

	s.cancel()
	select {
	case err := <-s.done:
		if err != nil {
			t.Fatalf("ServeDNS after cancel = %v, want nil", err)
		}
	case <-time.After(dnsTestTimeout):
		t.Fatal("ServeDNS did not return after cancel")
	}
	if _, err := s.ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after shutdown = %v, want net.ErrClosed", err)
	}
	if _, err := s.pc.WriteTo([]byte{0}, s.udp); !errors.Is(err, net.ErrClosed) {
		t.Errorf("WriteTo after shutdown = %v, want net.ErrClosed", err)
	}
	s.done <- nil // satisfy the cleanup's wait
}

func TestServeDNSBadZone(t *testing.T) {
	t.Parallel()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen UDP: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = pc.Close() //nolint:errcheck // test cleanup after a failed setup
		t.Fatalf("listen TCP: %v", err)
	}
	if err := ServeDNS(t.Context(), pc, ln, "."); err == nil {
		t.Fatal("ServeDNS with an empty zone succeeded")
	}
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("listener after a rejected zone = %v, want closed", err)
	}
}

func TestNormalizeDNSZone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{"jailoc.local", "jailoc.local", false},
		{"Jailoc.LOCAL.", "jailoc.local", false},
		{"", "", true},
		{".", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := normalizeDNSZone(tt.in)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("normalizeDNSZone(%q) = %q, %v, want %q (err %v)", tt.in, got, err, tt.want, tt.wantErr)
			}
		})
	}
}
