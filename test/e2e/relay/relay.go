// Package relay gives an end-to-end test an address it can name before the
// process that will answer there has started (a public URL is an OIDC
// redirect target, an issuer URL is written into the provider's own
// configuration). A port that was probed and released can be taken by
// anything before that process binds it, so a test never releases one: it
// listens here for its whole life, lets the kernel (or the container
// engine) pick the real port, and carries every connection there byte for
// byte. Nothing is parsed on the way, so what answers is that process alone.
package relay

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
)

// Relay is a listening address and where its connections go.
type Relay struct {
	ln net.Listener
	// ctx ends with the test.
	ctx context.Context

	mu     sync.Mutex
	target string
}

// New listens on a loopback port of the kernel's choosing until the test
// ends. Until To is called, connections are closed at once.
func New(tb testing.TB) *Relay {
	tb.Helper()
	ln, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	r := &Relay{ln: ln, ctx: tb.Context()}
	tb.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // closed with the test
			}
			go r.carry(conn)
		}
	}()
	return r
}

// Addr is the address clients connect to.
func (r *Relay) Addr() string { return r.ln.Addr().String() }

// To sets where connections go from now on: the bound address of the
// process under test.
func (r *Relay) To(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.target = addr
}

func (r *Relay) carry(client net.Conn) {
	defer func() { _ = client.Close() }()
	r.mu.Lock()
	target := r.target
	r.mu.Unlock()
	if target == "" {
		return // before the process is up: the client sees the connection end
	}
	server, err := (&net.Dialer{}).DialContext(r.ctx, "tcp", target)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	go func() {
		_, _ = io.Copy(server, client)
		// The client is done sending; the server may still be answering.
		if tcp, ok := server.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(client, server)
}
