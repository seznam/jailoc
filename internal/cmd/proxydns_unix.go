//go:build darwin || linux

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"syscall"

	"github.com/seznam/jailoc/internal/proxyhost"
)

// proxyDNS is the DNS listener of a running proxy: it answers the names under
// jailoc.local on loopback, UDP and TCP, so that the host's resolver needs no
// entry per route.
type proxyDNS struct {
	// addr is the address both the UDP and the TCP listener are bound to.
	addr string
	// done is closed when the listeners are closed and the server returned.
	done <-chan struct{}
}

// listenProxyDNS binds 127.0.0.1:port for UDP and TCP. It binds both or
// neither. Port 0 picks a free port that is free for both protocols.
func listenProxyDNS(ctx context.Context, port int) (net.PacketConn, net.Listener, error) {
	var lc net.ListenConfig
	addr := net.JoinHostPort(proxyLoopbackHost, strconv.Itoa(port))
	pc, err := lc.ListenPacket(ctx, "udp4", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen on %s (UDP): %w", addr, err)
	}
	if port == 0 {
		addr = pc.LocalAddr().String()
	}
	ln, err := lc.Listen(ctx, "tcp4", addr)
	if err != nil {
		_ = pc.Close()
		return nil, nil, fmt.Errorf("listen on %s (TCP): %w", addr, err)
	}
	return pc, ln, nil
}

// startProxyDNS binds the DNS listener on port and serves it until ctx ends.
// A bind failure is returned and leaves nothing running: the proxy goes on
// without DNS. A listener that fails later is reported on errw only, for the
// same reason.
func startProxyDNS(ctx context.Context, port int, errw io.Writer) (*proxyDNS, error) {
	pc, ln, err := listenProxyDNS(ctx, port)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := proxyhost.ServeDNS(ctx, pc, ln, proxyhost.ProxyZone); err != nil {
			_, _ = fmt.Fprintf(errw, "WARNING: the DNS listener stopped (%v); names under %s no longer resolve via the resolver, see `jailoc proxy status`\n", err, proxyDomain)
		}
	}()
	return &proxyDNS{addr: pc.LocalAddr().String(), done: done}, nil
}

// proxyDNSBindWarning is what the user is told when the DNS listener could not
// be bound and the proxy runs without it.
func proxyDNSBindWarning(port int, err error) string {
	why := err.Error()
	if errors.Is(err, syscall.EADDRINUSE) {
		why = fmt.Sprintf("port %d is in use (%v)", port, err)
	}
	return fmt.Sprintf("WARNING: could not start the DNS listener on %s:%d: %s; names under %s will not resolve via the resolver until it is free (change [proxy] dns_port or stop what uses it), see `jailoc proxy status`\n",
		proxyLoopbackHost, port, why, proxyDomain)
}

// wait blocks until the DNS server returned; a nil proxyDNS returns at once.
func (d *proxyDNS) wait() {
	if d != nil {
		<-d.done
	}
}

// listenAddr is the DNS address for the proxy state: empty without a listener.
func (d *proxyDNS) listenAddr() string {
	if d == nil {
		return ""
	}
	return d.addr
}
