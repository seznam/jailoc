//go:build vmintegration

package vmintegration

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/net/websocket"
)

// desktopListenersScript runs in the guest and checks what listens where: the
// Selkies server on guest loopback only, the relay on the NIC only, no VNC
// port, no X11 over TCP, nothing else owned by the agent user, and no UDP
// socket of the agent user (no WebRTC, no TURN).
const desktopListenersScript = `python3 - <<'PY'
import socket

def rows(path, v6):
    try:
        lines = open(path).read().splitlines()[1:]
    except FileNotFoundError:
        return
    for line in lines:
        f = line.split()
        addr, port = f[1].split(":")
        raw = bytes.fromhex(addr)
        if v6:
            ip = socket.inet_ntop(socket.AF_INET6, b"".join(raw[i:i + 4][::-1] for i in range(0, 16, 4)))
        else:
            ip = socket.inet_ntoa(raw[::-1])
        yield f[3], ip, int(port, 16), int(f[7])

listeners, owned = {}, {}
for path, v6 in (("/proc/net/tcp", False), ("/proc/net/tcp6", True)):
    for state, ip, port, uid in rows(path, v6):
        if state != "0A":
            continue
        listeners.setdefault(port, set()).add(ip)
        if uid == 1000:
            owned.setdefault(port, set()).add(ip)
udp = [(ip, port) for path, v6 in (("/proc/net/udp", False), ("/proc/net/udp6", True)) for _, ip, port, uid in rows(path, v6) if uid == 1000]

assert listeners.get(6080) == {"127.0.0.1"}, listeners
assert 5901 not in listeners, listeners
assert listeners.get(6081) == {"192.168.127.2"}, listeners
assert not [p for p in listeners if 6000 <= p <= 6009], listeners
assert owned == {6080: {"127.0.0.1"}}, owned
assert not udp, udp
print("listeners-ok")
PY`

var (
	// Xvfb starts at its largest screen; the first client resizes it.
	xdpyDimensions = regexp.MustCompile(`dimensions:\s+7680x4320 pixels`)
	xdpyDepth      = regexp.MustCompile(`depth of root window:\s+24 planes`)
	scriptSrc      = regexp.MustCompile(`<script[^>]*\ssrc="([^"]+)"`)
)

// checkSelkiesRelay fetches the Selkies web client from guest port 6080 over
// the proxy relay, the way the host proxy does.
func (d proxyVM) checkSelkiesRelay(ctx context.Context, t *testing.T) {
	t.Helper()
	status, body, err := d.get(ctx, desktopGuestPort, "/")
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusOK || !strings.Contains(body, "Selkies") {
		t.Fatalf("GET / on the desktop port = %d %q, want 200 with the Selkies web client", status, tail([]byte(body), 300))
	}
}

// checkGatewayDesktop checks that the signed-in client still gets the Selkies
// page of the desktop route through the gateway.
func checkGatewayDesktop(ctx context.Context, t *testing.T, gw *desktopGateway) {
	t.Helper()
	resp, body, err := gw.get(ctx, gw.client, desktopHost, "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Selkies") {
		t.Fatalf("signed-in GET / of the desktop route = %d %q, want 200 with the Selkies web client", resp.StatusCode, tail([]byte(body), 300))
	}
}

// checkRedirect checks that resp is a 303 to location.
func checkRedirect(t *testing.T, what string, resp *http.Response, location string) {
	t.Helper()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != location {
		t.Fatalf("%s = %d to %q, want 303 to %q", what, resp.StatusCode, resp.Header.Get("Location"), location)
	}
}

// checkStatus checks the status of a gateway response.
func checkStatus(t *testing.T, what string, resp *http.Response, err error, want int) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if resp.StatusCode != want {
		t.Fatalf("%s = %d, want %d", what, resp.StatusCode, want)
	}
}

// checkGatewayLogin walks the desktop route through the gateway the way a
// browser does: no session is refused (page and WebSocket), the one-time code
// signs in once, a foreign Origin is refused, and the signed-in page and each
// script it references are served.
func checkGatewayLogin(ctx context.Context, t *testing.T, gw *desktopGateway, code string) {
	t.Helper()
	resp, _, err := gw.get(ctx, gw.anon, desktopHost, "/")
	if err != nil {
		t.Fatal(err)
	}
	checkRedirect(t, "GET / without a session", resp, "/.jailoc/login")
	if _, err := gw.dialWebSocket(ctx, desktopHost, gw.origin(desktopHost), ""); !errors.Is(err, websocket.ErrBadStatus) {
		t.Fatalf("WebSocket upgrade without a session = %v, want a refused handshake", err)
	}
	resp, err = gw.login(ctx, desktopHost, "wrong-code")
	checkStatus(t, "login with a wrong code", resp, err, http.StatusUnauthorized)
	if code == "" {
		t.Fatalf("no login code for the auth route %s", desktopHost)
	}
	resp, err = gw.login(ctx, desktopHost, code)
	if err != nil {
		t.Fatal(err)
	}
	checkRedirect(t, "login with the one-time code", resp, "/")
	if !strings.Contains(gw.cookies(t, desktopHost), "__Host-jailoc=") {
		t.Fatal("login set no __Host-jailoc session cookie")
	}
	resp, err = gw.login(ctx, desktopHost, code)
	checkStatus(t, "second login with the same code", resp, err, http.StatusUnauthorized)
	// A signed-in page from another origin is refused.
	if _, err := gw.dialWebSocket(ctx, desktopHost, "https://evil.example", gw.cookies(t, desktopHost)); !errors.Is(err, websocket.ErrBadStatus) {
		t.Fatalf("WebSocket upgrade from a foreign Origin = %v, want a refused handshake", err)
	}

	resp, page, err := gw.get(ctx, gw.client, desktopHost, "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") || !strings.Contains(page, "Selkies") {
		t.Fatalf("signed-in GET / = %d %q %q, want the Selkies web client", resp.StatusCode, resp.Header.Get("Content-Type"), tail([]byte(page), 300))
	}
	base, err := url.Parse(gw.url(desktopHost, "/"))
	if err != nil {
		t.Fatal(err)
	}
	scripts := scriptSrc.FindAllStringSubmatch(page, -1)
	if len(scripts) == 0 {
		t.Fatalf("the Selkies page references no script:\n%s", tail([]byte(page), 800))
	}
	for _, m := range scripts {
		ref, err := base.Parse(m[1])
		if err != nil || ref.Host != base.Host {
			t.Fatalf("script %q is not a same-origin reference: %v", m[1], err)
		}
		resp, js, err := gw.get(ctx, gw.client, desktopHost, ref.RequestURI())
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "javascript") || js == "" {
			t.Fatalf("script %s = %d %q with %d bytes, want nonempty JavaScript", m[1], resp.StatusCode, resp.Header.Get("Content-Type"), len(js))
		}
	}
}
