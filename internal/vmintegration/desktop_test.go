//go:build vmintegration

package vmintegration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	guestcfg "github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/vm"
)

const desktopWorkspace = "desktopvm"

// TestDesktopProxy boots a desktop workspace with proxy auth on and checks the
// native Selkies desktop on the guest, on the guest proxy relay and through
// the real jailoc HTTPS gateway (login, web client, WebSocket video stream and
// X input), then that a reload adds a proxy route at once but leaves the
// desktop to a restart.
//
// It proves the transport: the page and its scripts are served, the stream
// carries real video and the input verbs reach X. It does not run a browser:
// page scripts, WebCodecs decoding and the CSP "worker-src 'none'" of the
// gateway are verified by hand in a real browser.
func TestDesktopProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	// Workspace paths may not live under /tmp, so the home is created in the
	// real home directory, like the home of TestWorkspaceVM.
	realHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(realHome, "jailoc-vm-desktop-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := proxyVM{name: desktopWorkspace, home: dir, project: filepath.Join(dir, "project"), desktop: true, chrome: true}
	d.writeConfig(t, "auth = true")
	t.Cleanup(func() {
		if t.Failed() {
			d.dumpLogs(t)
			t.Logf("==== desktop programs ====\n%s", d.desktopLogTail(context.Background()))
		}
		cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer ccancel()
		cmd := exec.CommandContext(cctx, binaryPath, "down", "--purge", desktopWorkspace) //nolint:gosec // G204: the jailoc binary under test
		cmd.Env = append(os.Environ(), "HOME="+d.home, "SSH_AUTH_SOCK=")
		_ = cmd.Run()
	})

	start := time.Now()
	d.jailoc(ctx, t, "up", desktopWorkspace)
	t.Logf("desktop up (image build included): %s", time.Since(start).Round(time.Second))

	t.Run("session display and X server", func(t *testing.T) {
		if got := d.mustGuest(ctx, t, "id -u"); got != "1000" {
			t.Fatalf("id -u = %q, want 1000", got)
		}
		if got := d.mustGuest(ctx, t, `/.jailoc/jailoc-guest run -- sh -c 'echo "$DISPLAY"'`); got != ":1" {
			t.Fatalf("session DISPLAY = %q, want :1", got)
		}
		info := d.mustGuest(ctx, t, `/.jailoc/jailoc-guest run -- sh -c 'xdpyinfo -display :1'`)
		if !xdpyDimensions.MatchString(info) || !xdpyDepth.MatchString(info) {
			t.Fatalf("display :1 is not 7680x4320 at depth 24:\n%s", tail([]byte(info), 800))
		}
		// No X11 over TCP: display :1 would be port 6001.
		if out, err := d.guest(ctx, t, "xdpyinfo -display 127.0.0.1:1"); err == nil {
			t.Fatalf("X server answers over TCP: %s", out)
		}
	})

	t.Run("desktop runs as the agent user and listens locally", func(t *testing.T) {
		out := d.mustGuest(ctx, t, "ps -eo uid=,args=")
		for _, name := range []string{"Xvfb", "openbox", "selkies"} {
			checkAgentProcess(t, out, name)
		}
		for _, gone := range []string{"Xtigervnc", "websockify"} {
			if strings.Contains(out, gone) {
				t.Errorf("%s runs in the guest, the desktop is Xvfb and Selkies:\n%s", gone, out)
			}
		}
		d.mustGuest(ctx, t, desktopListenersScript)
	})

	t.Run("Chrome serves CDP on loopback and comes back after it exits", func(t *testing.T) {
		if got := d.mustGuest(ctx, t, `/.jailoc/jailoc-guest run -- sh -c 'echo "$JAILOC_CHROME_CDP"'`); got != "http://127.0.0.1:9222" {
			t.Fatalf("session JAILOC_CHROME_CDP = %q, want http://127.0.0.1:9222", got)
		}
		// Chrome starts after the rest of the desktop and does not hold up the
		// boot, so its CDP server may still be coming up.
		const waitCDP = `for i in $(seq 240); do curl -fsS http://127.0.0.1:9222/json/version && exit 0; sleep 0.5; done; exit 1`
		if out := d.mustGuest(ctx, t, waitCDP); !strings.Contains(out, `"Browser"`) {
			t.Fatalf("CDP /json/version = %s, want the browser version", out)
		}
		// Google's launcher keeps its own path as the browser's argv[0]
		// (exec -a), so the browser shows up as google-chrome.
		checkAgentProcess(t, d.mustGuest(ctx, t, "ps -eo uid=,args="), "/opt/google/chrome/google-chrome")
		// The CDP port is bound to loopback only.
		if out, err := d.guest(ctx, t, "curl -fsS --max-time 5 http://192.168.127.2:9222/json/version"); err == nil {
			t.Fatalf("CDP answers on the guest NIC: %s", out)
		}
		// An OAuth callback cannot relay host requests to the desktop's ports.
		for _, port := range []int{guestcfg.DesktopPort, guestcfg.ChromeCDPPort} {
			register := fmt.Sprintf(`curl -s -o /dev/null -w '%%{http_code}' -X POST -d '{"port":%d,"path":"/cb"}' http://%s:%d/register`, port, vm.Gateway, guestcfg.OAuthCallbackPort)
			if got := d.mustGuest(ctx, t, register); got != "403" {
				t.Errorf("OAuth callback registration on guest port %d = %s, want 403", port, got)
			}
		}
		// The profile is a bind from the state disk, so it survives restarts.
		d.mustGuest(ctx, t, `grep -q ' /home/agent/.local/share/jailoc/chrome ' /proc/self/mountinfo`)
		// Stop the browser process, which leads Chrome's process group, and
		// wait until the whole group is gone: its helpers must not outlive it.
		const browser = `pgrep -o -f '^/opt/google/chrome/google-chrome '`
		old := d.mustGuest(ctx, t, `pid=$(`+browser+`) && kill "$pid" && for i in $(seq 200); do pgrep -g "$pid" >/dev/null || { echo "$pid"; exit 0; }; sleep 0.1; done; pgrep -a -g "$pid"; exit 1`)
		if out := d.mustGuest(ctx, t, waitCDP); !strings.Contains(out, `"Browser"`) {
			t.Fatalf("CDP after Chrome exited = %s, want the browser version", out)
		}
		if now := d.mustGuest(ctx, t, browser); now == old {
			t.Errorf("browser process %s still runs after it was stopped", now)
		}
	})

	t.Run("protect_git restrictions apply to the desktop workspace", func(t *testing.T) {
		if out, err := d.guest(ctx, t, "sudo -n id -u"); err == nil {
			t.Fatalf("sudo works with protect_git: %s", out)
		}
	})

	t.Run("Selkies over the proxy relay", func(t *testing.T) {
		d.checkSelkiesRelay(ctx, t)
		// The reconnect probe of the page: a plain GET of the WebSocket path
		// answers 204 while the websockets mode is active.
		if status, _, err := d.get(ctx, desktopGuestPort, "/api/websockets"); err != nil || status != http.StatusNoContent {
			t.Fatalf("GET /api/websockets = %d, %v, want 204", status, err)
		}
	})

	gw, codes := startDesktopGateway(ctx, t, d.stateDir(), map[string]uint16{desktopHost: desktopGuestPort})

	t.Run("gateway login and web client", func(t *testing.T) {
		checkGatewayLogin(ctx, t, gw, codes[desktopHost])
	})

	t.Run("WebSocket video stream and X input", func(t *testing.T) {
		s := gw.openSelkiesSession(ctx, t, desktopHost)
		frame, err := s.waitFor(90*time.Second, isVideo)
		if err != nil {
			t.Fatalf("no video frame from the stream: %v", err)
		}
		if err := checkVideoFrame(frame); err != nil {
			t.Fatalf("first video message (%d bytes): %v", len(frame.data), err)
		}
		t.Logf("first video message: type 0x%02x, %d bytes", frame.data[0], len(frame.data))
		s.drain()
		resized := fmt.Sprintf("%dx%d", desktopWidth, desktopHeight)
		d.waitGuest(ctx, t, 30*time.Second, "display resized to the client's "+resized,
			`/.jailoc/jailoc-guest run -- sh -c 'xdpyinfo -display :1 | grep -Eq "dimensions: +`+resized+` pixels"'`)

		d.startXev(ctx, t)
		t.Cleanup(func() {
			cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
			defer ccancel()
			_, _ = guestOutput(cctx, d.stateDir(), "pkill -x xev") // best effort: the tester dies with the VM anyway
		})
		for _, msg := range []string{"m,150,150,0,0", "m,200,200,0,0", "m,200,200,1,0", "m,200,200,0,0", "kd,107", "ku,107"} {
			s.send(t, msg)
		}
		seen := func(pattern string) string {
			return `tr '\n' ' ' < ` + xevLog + ` | tr -s ' ' | grep -Eq '` + pattern + `'`
		}
		d.waitGuest(ctx, t, 30*time.Second, "pointer motion at 150,150", seen(`MotionNotify event.{0,200}root:\(150,150\)`))
		d.waitGuest(ctx, t, 30*time.Second, "primary button press at 200,200", seen(`ButtonPress event.{0,200}root:\(200,200\).{0,60}button 1`))
		d.waitGuest(ctx, t, 30*time.Second, "key press of k", seen(`KeyPress event.{0,250}keysym 0x6b, k`))
	})

	t.Run("proxy route to a guest loopback server", func(t *testing.T) {
		// A reload adds a route beside the desktop with no restart.
		d.writeConfig(t, "auth = true\nfoo = 3000")
		if out := d.jailoc(ctx, t, "reload", desktopWorkspace); strings.Contains(out, "jailoc restart") {
			t.Fatalf("reload adding a route to a desktop workspace asks for a restart:\n%s", out)
		}
		d.mustGuest(ctx, t, "cd /tmp && echo desk-ok > index.html && setsid -f python3 -m http.server 3000 --bind 127.0.0.1 >/dev/null 2>&1")
		var (
			status int
			body   string
			err    error
		)
		for range 30 {
			status, body, err = d.get(ctx, 3000, "/index.html")
			if err == nil && status == http.StatusOK {
				break
			}
			time.Sleep(time.Second)
		}
		if err != nil || status != http.StatusOK || strings.TrimSpace(body) != "desk-ok" {
			t.Fatalf("GET /index.html via 3000 = %d %q, %v", status, body, err)
		}
		d.checkSelkiesRelay(ctx, t)

		// The gateway takes the new route live: the desktop route is unchanged,
		// so its signed-in session and login code stay, and only foo is new.
		newCodes, err := gw.update(map[string]uint16{desktopHost: desktopGuestPort, fooHost: 3000})
		if err != nil {
			t.Fatal(err)
		}
		if _, renewed := newCodes[desktopHost]; renewed || newCodes[fooHost] == "" {
			t.Fatalf("gateway update issued codes %v, want one for %s only", newCodes, fooHost)
		}
		checkGatewayDesktop(ctx, t, gw)
		resp, _, err := gw.get(ctx, gw.anon, fooHost, "/index.html")
		if err != nil {
			t.Fatal(err)
		}
		checkRedirect(t, "GET /index.html of foo without a session", resp, "/.jailoc/login")
		resp, err = gw.login(ctx, fooHost, newCodes[fooHost])
		checkStatus(t, "login to foo", resp, err, http.StatusSeeOther)
		resp, body, err = gw.get(ctx, gw.client, fooHost, "/index.html")
		checkStatus(t, "signed-in GET /index.html of foo", resp, err, http.StatusOK)
		if strings.TrimSpace(body) != "desk-ok" {
			t.Fatalf("signed-in GET /index.html of foo = %q, want desk-ok", body)
		}
	})

	t.Run("ports outside the allowlist are denied", func(t *testing.T) {
		// 3001 is not a route; 5901 was the VNC port of the old desktop, 6081
		// is the relay itself and 22 an arbitrary service. None of them is on
		// the allowlist.
		for _, port := range []uint16{3001, 5901, 6081, 22} {
			conn, err := vm.DialProxy(ctx, d.stateDir(), port)
			if err == nil {
				_ = conn.Close()
				t.Fatalf("DialProxy(%d) succeeded, want an error", port)
			}
			if !errors.Is(err, vm.ErrProxyDenied) {
				t.Errorf("DialProxy(%d) = %v, want ErrProxyDenied", port, err)
			}
		}
	})

	t.Run("reload reports a desktop toggle as restart-only", func(t *testing.T) {
		d.desktop, d.chrome = false, false
		d.writeConfig(t, "auth = true\nfoo = 3000")
		out := d.jailoc(ctx, t, "reload", desktopWorkspace)
		for _, want := range []string{"desktop.enable", "jailoc restart " + desktopWorkspace} {
			if !strings.Contains(out, want) {
				t.Fatalf("reload output misses %q:\n%s", want, out)
			}
		}
		// The running guest keeps its desktop and its route.
		d.checkSelkiesRelay(ctx, t)
		checkGatewayDesktop(ctx, t, gw)

		d.desktop, d.chrome = true, true
		d.writeConfig(t, "auth = true\nfoo = 3000")
		if out := d.jailoc(ctx, t, "reload", desktopWorkspace); strings.Contains(out, "jailoc restart") {
			t.Fatalf("reload of the unchanged settings asks for a restart:\n%s", out)
		}
	})
}

// checkAgentProcess fails t unless the `ps -eo uid=,args=` output out lists a
// process whose arguments contain name and every such process runs as the
// agent user.
func checkAgentProcess(t *testing.T, out, name string) {
	t.Helper()
	found := false
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.Contains(strings.Join(fields[1:], " "), name) {
			continue
		}
		found = true
		if fields[0] != "1000" {
			t.Errorf("%s runs as uid %s, want 1000: %s", name, fields[0], line)
		}
	}
	if !found {
		t.Errorf("no %s process in the guest:\n%s", name, out)
	}
}
