//go:build vmintegration

package vmintegration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seznam/jailoc/internal/proxy"
	"github.com/seznam/jailoc/internal/vm"
)

const (
	// desktopHost and fooHost are the hosts of the desktop route and of a
	// custom route "foo", named the way `jailoc proxy` names them.
	desktopHost = "desktop." + desktopWorkspace + ".jailoc.local"
	fooHost     = "foo." + desktopWorkspace + ".jailoc.local"
	// desktopGuestPort is the guest loopback port of the Selkies server.
	desktopGuestPort = 6080
)

// desktopGateway is the real jailoc HTTPS proxy (internal/proxy) serving the
// routes of the desktop workspace on an ephemeral loopback port with a real
// TLS certificate. The CLI proxy needs port 443, /etc/hosts entries and the
// listener broker, which a test host does not have; everything else is what
// the CLI runs: the same Server, with the guest relay of the VM as upstream.
// Every route has auth on, as with `auth = true` in the proxy table.
type desktopGateway struct {
	stateDir string
	cert     tls.Certificate
	pool     *x509.CertPool
	srv      *proxy.Server
	addr     string
	port     int
	jar      http.CookieJar
	// client holds the session cookies of its logins; anon holds none.
	client *http.Client
	anon   *http.Client
}

// startDesktopGateway serves guestPorts (host -> guest loopback port) and
// returns the gateway with the one-time login code of each route.
func startDesktopGateway(ctx context.Context, t *testing.T, stateDir string, guestPorts map[string]uint16) (*desktopGateway, map[string]string) {
	t.Helper()
	cert, pool := selfSignedCertificate(t, desktopHost, fooHost)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the gateway: %v", err)
	}
	tcp, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("gateway listener address %v is not TCP", ln.Addr())
	}
	g := &desktopGateway{stateDir: stateDir, cert: cert, pool: pool, addr: ln.Addr().String(), port: tcp.Port}
	if g.jar, err = cookiejar.New(nil); err != nil {
		t.Fatal(err)
	}
	g.client, g.anon = g.newClient(g.jar), g.newClient(nil)
	srv, codes, err := proxy.New(proxy.Config{Cert: cert, Routes: g.routes(guestPorts), HTTPSPort: g.port})
	if err != nil {
		_ = ln.Close()
		t.Fatalf("new gateway: %v", err)
	}
	g.srv = srv
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(sctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("gateway: %v", err)
		}
	})
	return g, codes
}

// selfSignedCertificate returns a TLS certificate for hosts and a pool that
// trusts it, as the proxy's CA does for the browser.
func selfSignedCertificate(t *testing.T, hosts ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: hosts,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// routes builds the authenticated routes of guestPorts, each dialing the
// guest proxy relay of the VM.
func (g *desktopGateway) routes(guestPorts map[string]uint16) []proxy.Route {
	routes := make([]proxy.Route, 0, len(guestPorts))
	for host, port := range guestPorts {
		routes = append(routes, proxy.Route{
			Host: host, Auth: true, Generation: "desktop-integration",
			Dial: func(ctx context.Context) (net.Conn, error) { return vm.DialProxy(ctx, g.stateDir, port) },
		})
	}
	return routes
}

// update replaces the routes the way a reload does and returns the login
// codes of the routes that are new.
func (g *desktopGateway) update(guestPorts map[string]uint16) (map[string]string, error) {
	codes, err := g.srv.Update(proxy.Config{Cert: g.cert, Routes: g.routes(guestPorts), HTTPSPort: g.port})
	if err != nil {
		return nil, fmt.Errorf("update gateway routes: %w", err)
	}
	return codes, nil
}

// newClient is a client that reaches the gateway for any route host, trusts
// only its certificate and leaves redirects to the caller.
func (g *desktopGateway) newClient(jar http.CookieJar) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{
		Timeout: 30 * time.Second, Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{RootCAs: g.pool, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, g.addr)
			},
		},
	}
}

func (g *desktopGateway) authority(host string) string {
	return net.JoinHostPort(host, strconv.Itoa(g.port))
}

// origin is the exact Origin a browser sends from the page of host.
func (g *desktopGateway) origin(host string) string { return "https://" + g.authority(host) }

func (g *desktopGateway) url(host, path string) string { return g.origin(host) + path }

// cookies is the Cookie header the signed-in client sends to host.
func (g *desktopGateway) cookies(t *testing.T, host string) string {
	t.Helper()
	u, err := url.Parse(g.url(host, "/"))
	if err != nil {
		t.Fatal(err)
	}
	var pairs []string
	for _, c := range g.jar.Cookies(u) {
		pairs = append(pairs, c.Name+"="+c.Value)
	}
	return strings.Join(pairs, "; ")
}

// get fetches path of host with client and returns the response (body
// already read and closed) and the body.
func (g *desktopGateway) get(ctx context.Context, client *http.Client, host, path string) (*http.Response, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.url(host, path), nil)
	if err != nil {
		return nil, "", fmt.Errorf("build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("GET %s: %w", g.url(host, path), err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp, "", fmt.Errorf("read body of %s: %w", path, err)
	}
	return resp, string(body), nil
}

// login submits code to the login form of host as a browser does, with the
// exact Origin, and returns the response.
func (g *desktopGateway) login(ctx context.Context, host, code string) (*http.Response, error) {
	form := url.Values{"code": {code}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url(host, "/.jailoc/login"), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", g.origin(host))
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("log in to %s: %w", host, err)
	}
	_ = resp.Body.Close()
	return resp, nil
}
