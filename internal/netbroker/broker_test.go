package netbroker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"github.com/seznam/jailoc/internal/sntp"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fakeGuest is a second userspace stack attached to the broker socket with
// the same framing a VMM uses.
func fakeGuest(t *testing.T, ctx context.Context, sock string) *stack.Stack {
	t.Helper()
	return fakeGuestMTU(t, ctx, sock, 1500)
}

// fakeGuestQueue is the frame queue of the fake guest's NIC, see fakeGuestMTU.
const fakeGuestQueue = 1 << 14

// fakeGuestMTU is fakeGuest with an interface MTU.
func fakeGuestMTU(t *testing.T, ctx context.Context, sock string, mtu uint32) *stack.Stack {
	t.Helper()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	t.Cleanup(s.Close)
	// The link drops a frame when its queue is full, and the queue fills while
	// the socket write below waits for the broker. A real guest NIC holds the
	// guest back instead, so the queue is larger than the frames TCP can have
	// in flight: tcp.MaxBufferSize (4 MiB) at MTU 1500 is under 3000 segments
	// per connection. With 256 the guest lost tens of frames per megabyte and
	// sometimes backed off retransmitting for longer than a test waits.
	link := channel.New(fakeGuestQueue, mtu+14, tcpip.LinkAddress("\x02\x00\x00\x00\x00\x02"))
	if err := s.CreateNIC(1, ethernet.New(link)); err != nil {
		t.Fatalf("guest nic: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4([4]byte{192, 168, 127, 2}), PrefixLen: 24},
	}, stack.AddressProperties{}); err != nil {
		t.Fatalf("guest addr: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv6.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom16(netip.MustParseAddr("fd00:127::2").As16()), PrefixLen: 64},
	}, stack.AddressProperties{}); err != nil {
		t.Fatalf("guest IPv6 addr: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: headerIPv4Any(), Gateway: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), NIC: 1},
		{Destination: header.IPv6EmptySubnet, Gateway: tcpip.AddrFrom16(netip.MustParseAddr("fe80::1").As16()), NIC: 1},
	})
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial broker: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	go func() {
		for {
			pkt := link.ReadContext(ctx)
			if pkt == nil {
				return
			}
			v := pkt.ToView()
			f := v.AsSlice()
			hdr := binary.BigEndian.AppendUint32(nil, uint32(len(f))) //nolint:gosec // test frame
			_, err := c.Write(append(hdr, f...))
			v.Release()
			pkt.DecRef()
			if err != nil {
				return
			}
		}
	}()
	go func() {
		var hdr [4]byte
		for {
			if _, err := io.ReadFull(c, hdr[:]); err != nil {
				return
			}
			f := make([]byte, binary.BigEndian.Uint32(hdr[:]))
			if _, err := io.ReadFull(c, f); err != nil {
				return
			}
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(f)})
			link.InjectInbound(0, pkt)
			pkt.DecRef()
		}
	}()
	return s
}

// freePort hands out ports from this window, below the default ephemeral
// ranges of Linux (32768-60999) and macOS (49152-65535). A port the kernel
// picked for a :0 bind is free only until the next :0 bind in this or any
// other test process gets it too; the kernel does not pick ports in the
// window, so between the probe in freePort and the bind in the test only
// sockets bound to an explicit port compete for them.
const (
	freePortFirst = 20000
	freePortLast  = 31999
)

var (
	usedPortsMu sync.Mutex
	usedPorts   = map[uint16]bool{}
	// nextPort starts at an offset of the process so test processes that run
	// at the same time probe different ports first.
	nextPort = freePortFirst + os.Getpid()%(freePortLast-freePortFirst+1)
)

// freePort returns a host loopback TCP port in the freePort window that no
// socket holds and that no running test of this process got. The port is
// handed out again once t ends; a socket the test left open makes the probe
// skip it until it closes.
//
// A test that forks (exec.Command, runUpstreamHelper) must not be parallel.
// The child holds a copy of every open descriptor until it execs, so a
// listener a parallel test closed and rebinds, like the OAuth callback on a
// retried registration, still owns its port in the child and the rebind fails
// with EADDRINUSE. Sequential tests finish before the parallel ones resume.
func freePort(t *testing.T) uint16 {
	t.Helper()
	usedPortsMu.Lock()
	defer usedPortsMu.Unlock()
	var lastErr error
	for range freePortLast - freePortFirst + 1 {
		p := uint16(nextPort) //nolint:gosec // G115: the window lies within uint16
		if nextPort++; nextPort > freePortLast {
			nextPort = freePortFirst
		}
		if usedPorts[p] {
			continue
		}
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(p))))
		if err != nil {
			lastErr = err
			continue
		}
		_ = l.Close()
		usedPorts[p] = true
		t.Cleanup(func() {
			usedPortsMu.Lock()
			defer usedPortsMu.Unlock()
			delete(usedPorts, p)
		})
		return p
	}
	t.Fatalf("no free port in %d-%d: %v", freePortFirst, freePortLast, lastErr)
	return 0
}

func TestBrokerEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Fake DNS upstream on host loopback: echoes the query with QR set.
	up, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("upstream: %v", err)
	}
	t.Cleanup(func() { _ = up.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, a, err := up.ReadFrom(buf)
			if err != nil {
				return
			}
			buf[2] |= 0x80
			_, _ = up.WriteTo(buf[:n], a)
		}
	}()

	ingress := freePort(t)
	pol, err := ParsePolicy([]byte(`{"dns_upstreams":["`+up.LocalAddr().String()+`"]}`), "test")
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	log := &syncBuf{}
	status := &syncBuf{}
	fwdSock := filepath.Join(t.TempDir(), "fwd.sock")
	tcpSvc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp service: %v", err)
	}
	t.Cleanup(func() { _ = tcpSvc.Close() })
	go func() {
		for {
			c, err := tcpSvc.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("hello from host tcp"))
			_ = c.Close()
		}
	}()
	svcSock := filepath.Join(t.TempDir(), "svc.sock")
	svc, err := net.Listen("unix", svcSock)
	if err != nil {
		t.Fatalf("service socket: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	go func() {
		for {
			c, err := svc.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("hello from host"))
			_ = c.Close()
		}
	}()
	b, err := New(Config{
		Subnet:  netip.MustParsePrefix("192.168.127.0/24"),
		Gateway: netip.MustParseAddr("192.168.127.1"),
		GuestIP: netip.MustParseAddr("192.168.127.2"),
		Forwards: []Forward{
			{Host: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), ingress), GuestPort: 4096},
			{UnixPath: fwdSock, GuestPort: 4096},
		},
		Services: []Service{
			{GuestPort: 7022, UnixPath: svcSock},
			{GuestPort: 9222, TCP: netip.MustParseAddrPort(tcpSvc.Addr().String())},
		},
		Log:    log,
		Status: status,
	}, pol)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sock := filepath.Join(t.TempDir(), "nic.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = b.Run(ctx, l) }()
	g := fakeGuest(t, ctx, sock)

	dial := func(ip [4]byte, port uint16) error {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		defer dcancel()
		c, err := gonet.DialContextTCP(dctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(ip), Port: port}, ipv4.ProtocolNumber)
		if err == nil {
			_ = c.Close()
		}
		return err
	}

	t.Run("private destination gets RST", func(t *testing.T) {
		err := dial([4]byte{10, 9, 9, 9}, 80)
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("dial 10.9.9.9:80 = %v, want connection refused", err)
		}
	})
	t.Run("gateway port other than DNS gets RST", func(t *testing.T) {
		if err := dial([4]byte{192, 168, 127, 1}, 22); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("dial gateway:22 = %v, want connection refused", err)
		}
	})
	t.Run("NTP on gateway answers with the host clock", func(t *testing.T) {
		c, err := gonet.DialUDP(g, nil, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: sntp.Port}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("dial ntp: %v", err)
		}
		defer func() { _ = c.Close() }()
		offset, err := sntp.Offset(c, 5*time.Second)
		if err != nil {
			t.Fatalf("query ntp: %v", err)
		}
		if offset.Abs() > time.Second {
			t.Fatalf("offset to the host clock = %s, want about 0", offset)
		}
	})
	t.Run("DNS on gateway is forwarded to the upstream", func(t *testing.T) {
		c, err := gonet.DialUDP(g, nil, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: 53}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("dial dns: %v", err)
		}
		defer func() { _ = c.Close() }()
		q := []byte{0xbe, 0xef, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0, 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1}
		if _, err := c.Write(q); err != nil {
			t.Fatalf("write: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 512)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if n != len(q) || buf[0] != 0xbe || buf[2]&0x80 == 0 {
			t.Fatalf("unexpected answer % x", buf[:n])
		}
	})
	t.Run("ingress reaches the guest listener", func(t *testing.T) {
		gl, err := gonet.ListenTCP(g, tcpip.FullAddress{NIC: 1, Port: 4096}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("guest listen: %v", err)
		}
		defer func() { _ = gl.Close() }()
		go func() {
			for range 2 {
				c, err := gl.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte("hello from guest"))
				_ = c.Close()
			}
		}()
		for _, target := range [][2]string{{"tcp", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), ingress).String()}, {"unix", fwdSock}} {
			c, err := net.DialTimeout(target[0], target[1], 5*time.Second)
			if err != nil {
				t.Fatalf("dial ingress %s: %v", target[0], err)
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			got, err := io.ReadAll(c)
			_ = c.Close()
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("read %s: %v", target[0], err)
			}
			if string(got) != "hello from guest" {
				t.Fatalf("ingress %s got %q", target[0], got)
			}
		}
	})
	t.Run("gateway service reaches the host unix socket", func(t *testing.T) {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		defer dcancel()
		c, err := gonet.DialContextTCP(dctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: 7022}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("dial service: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		got, _ := io.ReadAll(c)
		_ = c.Close()
		if string(got) != "hello from host" {
			t.Fatalf("service got %q", got)
		}
	})
	t.Run("gateway service reaches the host loopback port", func(t *testing.T) {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		defer dcancel()
		c, err := gonet.DialContextTCP(dctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: 9222}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("dial service: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		got, _ := io.ReadAll(c)
		_ = c.Close()
		if string(got) != "hello from host tcp" {
			t.Fatalf("service got %q", got)
		}
	})
	t.Run("runtime reload adds, moves and removes listeners", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("", "nb")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		echo := func(name string) string {
			path := filepath.Join(sockDir, name+".sock")
			l, err := net.Listen("unix", path)
			if err != nil {
				t.Fatalf("listen %s: %v", name, err)
			}
			t.Cleanup(func() { _ = l.Close() })
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					_, _ = c.Write([]byte(name))
					_ = c.Close()
				}
			}()
			return path
		}
		first, second := echo("first"), echo("second")
		readService := func() string {
			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			defer dcancel()
			c, err := gonet.DialContextTCP(dctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: 7023}, ipv4.ProtocolNumber)
			if err != nil {
				return "dial: " + err.Error()
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			got, _ := io.ReadAll(c)
			_ = c.Close()
			return string(got)
		}
		gl, err := gonet.ListenTCP(g, tcpip.FullAddress{NIC: 1, Port: 5000}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("guest listen: %v", err)
		}
		defer func() { _ = gl.Close() }()
		go func() {
			for {
				c, err := gl.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte("guest 5000"))
				_ = c.Close()
			}
		}()
		hostPort := freePort(t)
		host := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), hostPort).String()

		rt := &Runtime{
			Forwards: []RuntimeForward{{Host: host, GuestPort: 5000}},
			Services: []RuntimeService{{GuestPort: 7023, Path: first}},
		}
		if errs := b.ApplyRuntime(ctx, rt); len(errs) > 0 {
			t.Fatalf("apply: %v", errs)
		}
		c, err := net.DialTimeout("tcp", host, 5*time.Second)
		if err != nil {
			t.Fatalf("dial forward: %v", err)
		}
		got, _ := io.ReadAll(c)
		_ = c.Close()
		if string(got) != "guest 5000" {
			t.Fatalf("forward got %q", got)
		}
		if got := readService(); got != "first" {
			t.Fatalf("service got %q, want first", got)
		}

		rt = &Runtime{Services: []RuntimeService{{GuestPort: 7023, Path: second}}}
		if errs := b.ApplyRuntime(ctx, rt); len(errs) > 0 {
			t.Fatalf("apply: %v", errs)
		}
		if got := readService(); got != "second" {
			t.Fatalf("service after path change got %q, want second", got)
		}
		if c, err := net.DialTimeout("tcp", host, time.Second); err == nil {
			_ = c.Close()
			t.Fatalf("removed forward %s still accepts connections", host)
		}
		if errs := b.ApplyRuntime(ctx, &Runtime{}); len(errs) > 0 {
			t.Fatalf("apply empty: %v", errs)
		}
		if got := readService(); !strings.Contains(got, "refused") {
			t.Fatalf("removed service got %q, want refused", got)
		}
	})
	t.Run("removing a runtime service closes its open connections", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("", "nb")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		path := filepath.Join(sockDir, "agent.sock")
		hl, err := net.Listen("unix", path)
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		t.Cleanup(func() { _ = hl.Close() })
		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := hl.Accept()
			if err == nil {
				accepted <- c
			}
		}()
		if errs := b.ApplyRuntime(ctx, &Runtime{Services: []RuntimeService{{GuestPort: 7024, Path: path}}}); len(errs) > 0 {
			t.Fatalf("apply: %v", errs)
		}
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		defer dcancel()
		c, err := gonet.DialContextTCP(dctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: 7024}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("dial service: %v", err)
		}
		defer func() { _ = c.Close() }()
		var h net.Conn
		select {
		case h = <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatal("host socket did not get the connection")
		}
		defer func() { _ = h.Close() }()

		if errs := b.ApplyRuntime(ctx, &Runtime{}); len(errs) > 0 {
			t.Fatalf("apply empty: %v", errs)
		}
		_ = h.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := h.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("host side read = %v, want EOF after the service was removed", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var ne net.Error
		if _, err := c.Read(make([]byte, 1)); err == nil || (errors.As(err, &ne) && ne.Timeout()) {
			t.Fatalf("guest side read = %v, want the connection closed", err)
		}
	})
	t.Run("retargeting a runtime service closes connections to the old target", func(t *testing.T) {
		oldL, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen old: %v", err)
		}
		t.Cleanup(func() { _ = oldL.Close() })
		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := oldL.Accept()
			if err == nil {
				accepted <- c
			}
		}()
		newL, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen new: %v", err)
		}
		t.Cleanup(func() { _ = newL.Close() })
		go func() {
			for {
				c, err := newL.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte("new target"))
				_ = c.Close()
			}
		}()
		dialService := func() net.Conn {
			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			defer dcancel()
			c, err := gonet.DialContextTCP(dctx, g, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: 7025}, ipv4.ProtocolNumber)
			if err != nil {
				t.Fatalf("dial service: %v", err)
			}
			return c
		}

		if errs := b.ApplyRuntime(ctx, &Runtime{Services: []RuntimeService{{GuestPort: 7025, TCP: oldL.Addr().String()}}}); len(errs) > 0 {
			t.Fatalf("apply: %v", errs)
		}
		c := dialService()
		defer func() { _ = c.Close() }()
		var h net.Conn
		select {
		case h = <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatal("old target did not get the connection")
		}
		defer func() { _ = h.Close() }()

		if errs := b.ApplyRuntime(ctx, &Runtime{Services: []RuntimeService{{GuestPort: 7025, TCP: newL.Addr().String()}}}); len(errs) > 0 {
			t.Fatalf("apply retarget: %v", errs)
		}
		_ = h.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := h.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("old target read = %v, want EOF after the service was retargeted", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var ne net.Error
		if _, err := c.Read(make([]byte, 1)); err == nil || (errors.As(err, &ne) && ne.Timeout()) {
			t.Fatalf("guest side read = %v, want the connection closed", err)
		}
		nc := dialService()
		_ = nc.SetReadDeadline(time.Now().Add(5 * time.Second))
		got, _ := io.ReadAll(nc)
		_ = nc.Close()
		if string(got) != "new target" {
			t.Fatalf("retargeted service got %q, want new target", got)
		}
		if errs := b.ApplyRuntime(ctx, &Runtime{}); len(errs) > 0 {
			t.Fatalf("apply empty: %v", errs)
		}
	})
	t.Run("blocked DNS zone gets NXDOMAIN", func(t *testing.T) {
		filtered, err := ParsePolicy([]byte(`{"dns_upstreams":["`+up.LocalAddr().String()+`"],"dns_blocked_zones":["Example.COM."]}`), "filtered")
		if err != nil {
			t.Fatalf("policy: %v", err)
		}
		b.SetPolicy(filtered)
		defer b.SetPolicy(pol)
		c, err := gonet.DialUDP(g, nil, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{192, 168, 127, 1}), Port: 53}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("dial dns: %v", err)
		}
		defer func() { _ = c.Close() }()
		q := []byte{0xca, 0xfe, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0, 3, 'w', 'w', 'w', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'c', 'o', 'm', 0, 0, 1, 0, 1}
		if _, err := c.Write(q); err != nil {
			t.Fatalf("write: %v", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 512)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if n < 12 || buf[0] != 0xca || buf[2]&0x80 == 0 || buf[3]&0x0f != 3 {
			t.Fatalf("want NXDOMAIN, got % x", buf[:n])
		}
	})
	t.Run("fail-closed policy denies public destinations", func(t *testing.T) {
		b.SetPolicy(DenyAll("test"))
		defer b.SetPolicy(pol)
		if err := dial([4]byte{1, 1, 1, 1}, 443); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("dial 1.1.1.1:443 under deny-all = %v, want connection refused", err)
		}
	})

	for _, want := range []string{`"reason":"denied-range"`, `"reason":"gateway"`, `"reason":"fail-closed"`, `"event":"dns"`, `"event":"ingress"`} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("decision log missing %s:\n%s", want, log.String())
		}
	}
	if got := status.String(); !strings.HasPrefix(got, "ready\nnic connected\n") {
		t.Errorf("status lines = %q, want ready then nic connected", got)
	}
}
