//go:build darwin || linux

package cmd

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/seznam/jailoc/internal/guest"
	"github.com/seznam/jailoc/internal/guest/session"
)

func TestGuestExecCommand(t *testing.T) {
	t.Parallel()
	env := []string{"TERM=xterm", "COLORTERM=truecolor"}
	args := []string{"agent-canvas", "-p", "8000"}
	tests := []struct {
		name   string
		detach bool
		want   []string
	}{
		{"attached", false, []string{guest.BinaryPath, "run", "-C", "/src", "-e", "TERM=xterm", "-e", "COLORTERM=truecolor", "--", "agent-canvas", "-p", "8000"}},
		{"detached", true, []string{guest.BinaryPath, "session", "open", "--new", "--exec", "-C", "/src", "-e", "TERM=xterm", "-e", "COLORTERM=truecolor", "--", "agent-canvas", "-p", "8000"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := guestExecCommand("/src", env, args, tt.detach); !slices.Equal(got, tt.want) {
				t.Fatalf("guestExecCommand = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReadSessionID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		frames  []session.Frame
		want    string
		wantErr string
	}{
		{"info", []session.Frame{{Type: session.FrameInfo, Payload: []byte("a1b2c3")}, {Type: session.FrameStarted}}, "a1b2c3", ""},
		{"empty info", []session.Frame{{Type: session.FrameInfo}}, "", "unexpected frame"},
		{"other frame", []session.Frame{{Type: session.FrameData, Payload: []byte("x")}}, "", "unexpected frame"},
		{"no frame", nil, "", "read session ID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			for _, f := range tt.frames {
				if err := session.WriteFrame(&buf, f); err != nil {
					t.Fatal(err)
				}
			}
			got, err := readSessionID(&buf)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("readSessionID error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("readSessionID = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
