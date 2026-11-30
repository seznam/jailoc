package proxyhost

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// ProxyZone is the DNS zone the proxy answers for: the zone itself and every
// name below it resolve to the loopback addresses.
const ProxyZone = "jailoc.local"

const (
	// dnsTTL is short so that stopping the proxy takes effect quickly.
	dnsTTL = 5
	// dnsUDPBuf bounds the UDP queries read; real queries are far smaller.
	dnsUDPBuf = 4096
	// dnsMaxTCPMessage bounds one length-prefixed TCP query.
	dnsMaxTCPMessage = 4096
	// dnsMaxTCPConns bounds concurrently served TCP connections.
	dnsMaxTCPConns = 64
	// dnsTCPIdle is how long a TCP connection may wait for the next query.
	dnsTCPIdle = 5 * time.Second
	// dnsTCPLifetime caps the total life of one TCP connection.
	dnsTCPLifetime = 30 * time.Second
	// dnsEDNSPayload is the UDP payload size advertised when a query carries EDNS.
	dnsEDNSPayload = 1232
)

var (
	dnsLoopback4 = [4]byte{127, 0, 0, 1}
	dnsLoopback6 = [16]byte{15: 1}
)

// ServeDNS answers DNS queries for zone on pc (UDP) and ln (TCP, length
// prefixed) until ctx is done, then closes both and returns nil. A, AAAA at
// the zone apex or any name below it (case-insensitively) resolve to 127.0.0.1
// and ::1; every other type in the zone gets NOERROR with no answers, as the
// browsers' HTTPS/SVCB queries need; names outside the zone get REFUSED.
// Malformed messages are ignored. Names are never logged. It returns a non-nil
// error only when a listener fails before ctx is done.
func ServeDNS(ctx context.Context, pc net.PacketConn, ln net.Listener, zone string) error {
	z, err := normalizeDNSZone(zone)
	if err != nil {
		return errors.Join(fmt.Errorf("serve DNS: %w", err), pc.Close(), ln.Close())
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var closeOnce sync.Once
	closeBoth := func() { closeOnce.Do(func() { _ = pc.Close(); _ = ln.Close() }) } //nolint:errcheck // shutdown: both are being abandoned
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	defer closeBoth()

	errs := make(chan error, 2)
	go func() { errs <- servePacketDNS(ctx, pc, z) }()
	go func() { errs <- serveStreamDNS(ctx, ln, z) }()

	var first error
	for range 2 {
		err := <-errs
		if first == nil && err != nil {
			first = err
		}
		// Whichever loop ends first takes the other down with it.
		cancel()
	}
	return first
}

// normalizeDNSZone returns zone lowercased without a trailing dot.
func normalizeDNSZone(zone string) (string, error) {
	z := strings.ToLower(strings.TrimSuffix(zone, "."))
	if z == "" {
		return "", errors.New("zone is empty")
	}
	if _, err := dnsmessage.NewName(z + "."); err != nil {
		return "", fmt.Errorf("zone %q: %w", zone, err)
	}
	return z, nil
}

// inDNSZone reports whether name (absolute, any case) is zone or below it.
func inDNSZone(name dnsmessage.Name, zone string) bool {
	n := strings.ToLower(strings.TrimSuffix(name.String(), "."))
	return n == zone || strings.HasSuffix(n, "."+zone)
}

func servePacketDNS(ctx context.Context, pc net.PacketConn, zone string) error {
	buf := make([]byte, dnsUDPBuf)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("serve DNS: read UDP query: %w", err)
		}
		resp, ok := answerDNS(buf[:n], zone)
		if !ok {
			continue
		}
		if _, err := pc.WriteTo(resp, addr); err != nil && (ctx.Err() != nil || errors.Is(err, net.ErrClosed)) {
			return nil
		}
		// A failed reply to one client is that client's loss, not the server's.
	}
}

func serveStreamDNS(ctx context.Context, ln net.Listener, zone string) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, dnsMaxTCPConns)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("serve DNS: accept TCP connection: %w", err)
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close() //nolint:errcheck // over the connection limit: dropped
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			serveDNSConn(ctx, conn, zone)
		}()
	}
}

// serveDNSConn answers length-prefixed queries on conn until the client goes
// idle, sends something unusable, hits the lifetime cap or ctx is done.
func serveDNSConn(ctx context.Context, conn net.Conn, zone string) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() }) //nolint:errcheck // shutdown
	defer stop()
	defer func() { _ = conn.Close() }() //nolint:errcheck // the connection is finished either way

	deadline := time.Now().Add(dnsTCPLifetime)
	var hdr [2]byte
	for {
		next := time.Now().Add(dnsTCPIdle)
		if next.After(deadline) {
			next = deadline
		}
		if err := conn.SetDeadline(next); err != nil {
			return
		}
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		size := int(binary.BigEndian.Uint16(hdr[:]))
		if size == 0 || size > dnsMaxTCPMessage {
			return
		}
		msg := make([]byte, size)
		if _, err := io.ReadFull(conn, msg); err != nil {
			return
		}
		resp, ok := answerDNS(msg, zone)
		if !ok {
			continue
		}
		out := make([]byte, 2, 2+len(resp))
		binary.BigEndian.PutUint16(out, uint16(len(resp))) //nolint:gosec // G115: responses are far below 64 KiB
		if _, err := conn.Write(append(out, resp...)); err != nil {
			return
		}
	}
}

// answerDNS builds the reply to the wire-format query req, or reports false
// when req is malformed or not a query and must be ignored.
func answerDNS(req []byte, zone string) ([]byte, bool) {
	var p dnsmessage.Parser
	h, err := p.Start(req)
	if err != nil || h.Response {
		return nil, false
	}
	qs, err := p.AllQuestions()
	if err != nil {
		return nil, false
	}
	if err := p.SkipAllAnswers(); err != nil {
		return nil, false
	}
	if err := p.SkipAllAuthorities(); err != nil {
		return nil, false
	}
	edns := false
	for {
		rh, err := p.AdditionalHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			break
		}
		if err != nil {
			return nil, false
		}
		edns = edns || rh.Type == dnsmessage.TypeOPT
		if err := p.SkipAdditional(); err != nil {
			return nil, false
		}
	}

	reply := dnsmessage.Header{
		ID:               h.ID,
		Response:         true,
		OpCode:           h.OpCode,
		RecursionDesired: h.RecursionDesired,
	}
	var answer *dnsmessage.Resource
	switch {
	case len(qs) != 1:
		reply.RCode = dnsmessage.RCodeFormatError
		qs = nil
	case h.OpCode != 0:
		reply.RCode = dnsmessage.RCodeNotImplemented
	case !inDNSZone(qs[0].Name, zone):
		reply.RCode = dnsmessage.RCodeRefused
	default:
		reply.Authoritative = true
		answer = zoneAnswer(qs[0])
	}

	b := dnsmessage.NewBuilder(make([]byte, 0, 512), reply)
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, false
	}
	for _, q := range qs {
		if err := b.Question(q); err != nil {
			return nil, false
		}
	}
	if answer != nil {
		if err := b.StartAnswers(); err != nil {
			return nil, false
		}
		var err error
		switch body := answer.Body.(type) {
		case *dnsmessage.AResource:
			err = b.AResource(answer.Header, *body)
		case *dnsmessage.AAAAResource:
			err = b.AAAAResource(answer.Header, *body)
		}
		if err != nil {
			return nil, false
		}
	}
	if edns {
		if err := b.StartAdditionals(); err != nil {
			return nil, false
		}
		var opt dnsmessage.ResourceHeader
		if err := opt.SetEDNS0(dnsEDNSPayload, dnsmessage.RCodeSuccess, false); err != nil {
			return nil, false
		}
		if err := b.OPTResource(opt, dnsmessage.OPTResource{}); err != nil {
			return nil, false
		}
	}
	resp, err := b.Finish()
	if err != nil {
		return nil, false
	}
	return resp, true
}

// zoneAnswer returns the loopback record for an A or AAAA question, or nil
// when the name exists but has no data of the asked type.
func zoneAnswer(q dnsmessage.Question) *dnsmessage.Resource {
	if q.Class != dnsmessage.ClassINET {
		return nil
	}
	rh := dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: dnsmessage.ClassINET, TTL: dnsTTL}
	switch q.Type {
	case dnsmessage.TypeA:
		return &dnsmessage.Resource{Header: rh, Body: &dnsmessage.AResource{A: dnsLoopback4}}
	case dnsmessage.TypeAAAA:
		return &dnsmessage.Resource{Header: rh, Body: &dnsmessage.AAAAResource{AAAA: dnsLoopback6}}
	default:
		return nil
	}
}
