//go:build e2e && unix

package e2e

import (
	"io"
	"net"
	"sync"
	"testing"
)

// relay is the address readers use in a test that has to name it before
// the binary starts (the public URL is the OIDC redirect target). A port
// that was probed and released can be taken by anything before the binary
// binds it, so the test never releases one: it listens here for its whole
// life, lets the kernel pick the binary's port, and carries every
// connection there byte for byte. Nothing is parsed on the way, so what
// answers is the binary alone.
type relay struct {
	ln net.Listener

	mu     sync.Mutex
	target string
}

func newRelay(t *testing.T) *relay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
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
func (r *relay) Addr() string { return r.ln.Addr().String() }

// To sets where connections go from now on: the binary's bound address.
func (r *relay) To(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.target = addr
}

func (r *relay) carry(client net.Conn) {
	defer func() { _ = client.Close() }()
	r.mu.Lock()
	target := r.target
	r.mu.Unlock()
	if target == "" {
		return // before the binary is up: the client sees the connection end
	}
	server, err := net.Dial("tcp", target)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	go func() {
		_, _ = io.Copy(server, client)
		// The client is done sending; the binary may still be answering.
		if tcp, ok := server.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(client, server)
}
