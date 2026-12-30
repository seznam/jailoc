//go:build darwin || linux

package cmd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// cancelTestServer answers exec requests and keeps the command running until
// the client sends a signal request or closes the channel.
func cancelTestServer(t *testing.T) (*ssh.Client, func() []string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var signals []string
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			return
		}
		defer func() { _ = sc.Close() }()
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			ch, chReqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go func() {
				defer func() { _ = ch.Close() }()
				for req := range chReqs {
					switch req.Type {
					case "exec":
						_ = req.Reply(true, nil)
					case "signal":
						var payload struct{ Signal string }
						_ = ssh.Unmarshal(req.Payload, &payload)
						mu.Lock()
						signals = append(signals, payload.Signal)
						mu.Unlock()
						_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{143}))
						return
					default:
						if req.WantReply {
							_ = req.Reply(false, nil)
						}
					}
				}
			}()
		}
	}()
	client, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		User:            "agent",
		HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), signals...)
	}
}

func TestRunSessionUntilCancelledStopsGuestCommand(t *testing.T) {
	t.Parallel()
	client, signals := cancelTestServer(t)
	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	defer func() { _ = sess.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	finished := make(chan error, 1)
	go func() { finished <- runSessionUntilCancelled(ctx, sess, "sleep 1000") }()

	select {
	case err := <-finished:
		var exitErr exitStatusError
		if !errors.As(err, &exitErr) || exitErr.code != 143 {
			t.Fatalf("cancelled exec error = %v, want exit status 143", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled exec did not return")
	}
	if got := signals(); len(got) != 1 || got[0] != "TERM" {
		t.Fatalf("guest signals = %v, want [TERM]", got)
	}
}
