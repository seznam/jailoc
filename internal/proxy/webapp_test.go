package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestWebAppManifestAndIcon(t *testing.T) {
	t.Parallel()
	icon := []byte("\x89PNG test icon")
	var upstream atomic.Int32
	x := startServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstream.Add(1)
		_, _ = io.WriteString(w, `{"name":"Selkies"}`)
	}), func(g *Server) {
		r := g.routes[hostA]
		r.App = &WebApp{Name: "jailoc ws-one", Icon: icon, IconPaths: []string{"/favicon.png"}}
		g.routes[hostA] = r
	})
	clientA, clientB := x.client(t, hostA), x.client(t, hostB)
	body := func(t *testing.T, res *http.Response) []byte {
		t.Helper()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// The icon needs no login.
	res := request(t, clientA, newRequest(t, "GET", hostA, appIconPath), 200)
	if got := res.Header.Get("Content-Type"); got != "image/png" {
		t.Errorf("icon Content-Type %q", got)
	}
	if b := body(t, res); !bytes.Equal(b, icon) {
		t.Errorf("icon body %q", b)
	}
	if b := body(t, request(t, clientA, newRequest(t, "HEAD", hostA, appIconPath), 200)); len(b) != 0 {
		t.Errorf("HEAD icon body %q", b)
	}
	post := newRequest(t, "POST", hostA, appIconPath)
	post.Header.Set("Origin", "https://"+hostA)
	request(t, clientA, post, 405)
	request(t, clientB, newRequest(t, "GET", hostB, appIconPath), 404)

	// The manifest sits behind the route's login.
	if got := request(t, clientA, newRequest(t, "GET", hostA, manifestPath), 303).Header.Get("Location"); got != "/.jailoc/login" {
		t.Errorf("unauthenticated manifest redirects to %q", got)
	}
	cookieA := loginCookie(t, x, hostA)
	req := newRequest(t, "GET", hostA, manifestPath)
	req.AddCookie(cookieA)
	res = request(t, clientA, req, 200)
	if got := res.Header.Get("Content-Type"); got != "application/manifest+json" {
		t.Errorf("manifest Content-Type %q", got)
	}
	var m manifest
	if err := json.Unmarshal(body(t, res), &m); err != nil {
		t.Fatal(err)
	}
	if m.Name != "jailoc ws-one" || m.ShortName != "jailoc ws-one" || m.StartURL != "." || len(m.Icons) != 1 || m.Icons[0].Src != appIconPath {
		t.Errorf("manifest %+v", m)
	}

	// The page's own icon paths sit behind the login too.
	request(t, clientA, newRequest(t, "GET", hostA, "/favicon.png"), 303)
	req = newRequest(t, "GET", hostA, "/favicon.png")
	req.AddCookie(cookieA)
	res = request(t, clientA, req, 200)
	if got := res.Header.Get("Content-Type"); got != "image/png" {
		t.Errorf("favicon Content-Type %q", got)
	}
	if b := body(t, res); !bytes.Equal(b, icon) {
		t.Errorf("favicon body %q", b)
	}
	if n := upstream.Load(); n != 0 {
		t.Fatalf("upstream dialed %d times for the app assets", n)
	}

	// A route without an app proxies its manifest and icons.
	cookieB := loginCookie(t, x, hostB)
	for _, path := range []string{manifestPath, "/favicon.png"} {
		req = newRequest(t, "GET", hostB, path)
		req.AddCookie(cookieB)
		if b := body(t, request(t, clientB, req, 200)); string(b) != `{"name":"Selkies"}` {
			t.Errorf("proxied %s %q", path, b)
		}
	}
	if n := upstream.Load(); n != 2 {
		t.Errorf("upstream dialed %d times, want 2", n)
	}
}
