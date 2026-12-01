//go:build vmintegration

package vmintegration

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/seznam/jailoc/internal/vm"
)

// The Selkies 2.2.1 WebSocket wire, as read in src/selkies/websockets_mode.py
// and addons/selkies-web-core/selkies-ws-core.js: the page opens
// <origin>/api/websockets (wss when the page is https), the server sends the
// text "MODE websockets" and the client its "SETTINGS,{json}". Binary messages
// are typed by the first byte: 0x03 is a JPEG stripe (u8 reserved, u16 frame
// id, u16 stripe Y, JPEG data, 6-byte header), 0x04 an H.264 stripe (u8 kind,
// u16 frame id, u16 stripe Y, u16 width, u16 height, u16 reference id, then
// the coded data, 12-byte header), all big endian. Input verbs are text:
// "m,x,y,buttonMask,scroll" (absolute pointer, bit 0 the primary button) and
// "kd,keysym" / "ku,keysym".
const (
	selkiesJPEGStripe  = 0x03
	selkiesH264Stripe  = 0x04
	jpegHeaderLen      = 6
	h264HeaderLen      = 12
	desktopWidth       = 1600 // the client's size; the display resizes to it
	desktopHeight      = 1000
	selkiesModeMessage = "MODE websockets"
	xevLog             = "/tmp/jailoc-xev.log"
)

// wsMessage is one WebSocket message with its frame type.
type wsMessage struct {
	binary bool
	data   []byte
}

// wsMessageCodec receives a message together with its frame type, which
// websocket.Message hides.
var wsMessageCodec = websocket.Codec{
	Marshal: func(any) ([]byte, byte, error) { return nil, websocket.UnknownFrame, websocket.ErrNotSupported },
	Unmarshal: func(data []byte, payloadType byte, v any) error {
		m, ok := v.(*wsMessage)
		if !ok {
			return fmt.Errorf("unexpected receive target %T", v)
		}
		*m = wsMessage{binary: payloadType == websocket.BinaryFrame, data: bytes.Clone(data)}
		return nil
	},
}

// dialWebSocket opens /api/websockets of host through the gateway the way a
// page does: over the TLS of the route, with the given Origin and Cookie
// header (empty for none). A refused upgrade is an error.
func (g *desktopGateway) dialWebSocket(ctx context.Context, host, origin, cookie string) (*websocket.Conn, error) {
	cfg, err := websocket.NewConfig("wss://"+g.authority(host)+"/api/websockets", origin)
	if err != nil {
		return nil, fmt.Errorf("WebSocket config: %w", err)
	}
	if cookie != "" {
		cfg.Header.Set("Cookie", cookie)
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config:    &tls.Config{RootCAs: g.pool, ServerName: host, MinVersion: tls.VersionTLS12},
	}
	conn, err := dialer.DialContext(ctx, "tcp", g.addr)
	if err != nil {
		return nil, fmt.Errorf("dial gateway: %w", err)
	}
	// The handshake is the only part with a deadline of its own; the reads
	// that follow set theirs.
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("set handshake deadline: %w", err)
	}
	ws, err := websocket.NewClient(cfg, conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("WebSocket handshake with %s: %w", host, err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("clear handshake deadline: %w", err)
	}
	return ws, nil
}

// selkiesSession is one signed-in stream of the desktop.
type selkiesSession struct {
	ws *websocket.Conn
	// text keeps the first control messages, for failure output.
	text []string
}

// openSelkiesSession connects with the signed-in client's cookies and exact
// Origin, waits for the server's mode message and sends the page's initial
// settings (the client's display size) and the video start.
func (g *desktopGateway) openSelkiesSession(ctx context.Context, t *testing.T, host string) *selkiesSession {
	t.Helper()
	ws, err := g.dialWebSocket(ctx, host, g.origin(host), g.cookies(t, host))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	s := &selkiesSession{ws: ws}
	if _, err := s.waitFor(30*time.Second, func(m wsMessage) bool { return !m.binary && string(m.data) == selkiesModeMessage }); err != nil {
		t.Fatalf("waiting for %q: %v", selkiesModeMessage, err)
	}
	settings, err := json.Marshal(map[string]any{
		"displayId": "primary", "tabId": "jailoc-integration", "manual_resolution": false,
		"initialClientWidth": desktopWidth, "initialClientHeight": desktopHeight, "audioRedundancy": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.send(t, "SETTINGS,"+string(settings))
	s.send(t, "START_VIDEO")
	return s
}

func (s *selkiesSession) send(t *testing.T, msg string) {
	t.Helper()
	if err := websocket.Message.Send(s.ws, msg); err != nil {
		t.Fatalf("send %q: %v", msg, err)
	}
}

// waitFor reads messages until match accepts one or timeout passes.
func (s *selkiesSession) waitFor(timeout time.Duration, match func(wsMessage) bool) (wsMessage, error) {
	deadline := time.Now().Add(timeout)
	for {
		if err := s.ws.SetReadDeadline(deadline); err != nil {
			return wsMessage{}, fmt.Errorf("set read deadline: %w", err)
		}
		var m wsMessage
		if err := wsMessageCodec.Receive(s.ws, &m); err != nil {
			return wsMessage{}, fmt.Errorf("receive: %w (control messages so far: %q)", err, s.text)
		}
		if !m.binary && len(s.text) < 20 {
			s.text = append(s.text, string(m.data[:min(len(m.data), 100)]))
		}
		if match(m) {
			return m, nil
		}
	}
}

// drain reads and drops everything until the socket closes, so the server
// never waits on a client that stopped reading while the test inspects X.
func (s *selkiesSession) drain() {
	go func() {
		for {
			var m wsMessage
			if err := wsMessageCodec.Receive(s.ws, &m); err != nil {
				return
			}
		}
	}()
}

// checkVideoFrame verifies that m is a nonempty picture of the desktop at
// the client's size: a JPEG stripe with the JPEG magic or an H.264 stripe
// whose header sizes fit that size.
func checkVideoFrame(m wsMessage) error {
	if !m.binary || len(m.data) == 0 {
		return errors.New("not a binary message")
	}
	switch m.data[0] {
	case selkiesJPEGStripe:
		if len(m.data) < jpegHeaderLen+2 || m.data[jpegHeaderLen] != 0xFF || m.data[jpegHeaderLen+1] != 0xD8 {
			return fmt.Errorf("JPEG stripe of %d bytes lacks the JPEG magic", len(m.data))
		}
	case selkiesH264Stripe:
		if len(m.data) <= h264HeaderLen {
			return fmt.Errorf("H.264 stripe of %d bytes has no coded data", len(m.data))
		}
		w, h := binary.BigEndian.Uint16(m.data[6:8]), binary.BigEndian.Uint16(m.data[8:10])
		if w == 0 || h == 0 || w > desktopWidth || h > desktopHeight {
			return fmt.Errorf("H.264 stripe size %dx%d does not fit %dx%d", w, h, desktopWidth, desktopHeight)
		}
	default:
		return fmt.Errorf("message type 0x%02x is not video", m.data[0])
	}
	return nil
}

func isVideo(m wsMessage) bool {
	return m.binary && len(m.data) > 0 && (m.data[0] == selkiesJPEGStripe || m.data[0] == selkiesH264Stripe)
}

// waitGuest polls command in the guest until it exits 0.
func (d proxyVM) waitGuest(ctx context.Context, t *testing.T, timeout time.Duration, what, command string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		out, err := d.guest(ctx, t, command)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not seen within %s: %v\n%s", what, timeout, err, out)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// startXev opens an X event tester window at 100,100 (400x300) on the
// desktop, as an agent session would, and returns once the window manager has
// mapped it. It logs the pointer and keyboard events it receives to xevLog.
func (d proxyVM) startXev(ctx context.Context, t *testing.T) {
	t.Helper()
	d.mustGuest(ctx, t, `/.jailoc/jailoc-guest run -- sh -c 'rm -f `+xevLog+`; setsid -f xev -geometry 400x300+100+100 -event mouse -event keyboard >`+xevLog+` 2>&1 </dev/null'`)
	d.waitGuest(ctx, t, 30*time.Second, "the xev window", `/.jailoc/jailoc-guest run -- sh -c 'xwininfo -root -tree | grep -q "Event Tester"'`)
}

// desktopLogTail is the end of the desktop programs' logs in the guest, for a
// failed run. It never fails the test: the VM may be gone.
func (d proxyVM) desktopLogTail(ctx context.Context) string {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := guestOutput(cctx, d.stateDir(), "tail -n 100 /var/log/jailoc-desktop-*.log")
	if err != nil {
		return fmt.Sprintf("desktop logs unavailable: %v", err)
	}
	return strings.TrimSpace(out)
}

// guestOutput runs command in the VM of stateDir as the agent user and
// returns its combined output. Canceling ctx aborts it.
func guestOutput(ctx context.Context, stateDir, command string) (string, error) {
	client, err := vm.DialSSH(ctx, stateDir)
	if err != nil {
		return "", fmt.Errorf("dial VM: %w", err)
	}
	defer func() { _ = client.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	sess, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("ssh session: %w", err)
	}
	defer func() { _ = sess.Close() }()
	out, err := sess.CombinedOutput(command)
	if err != nil {
		return string(out), fmt.Errorf("run %q: %w", command, err)
	}
	return string(out), nil
}
