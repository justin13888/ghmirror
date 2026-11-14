//go:build e2e && unix

package e2e

import (
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"
)

// The first SIGTERM asks for a graceful shutdown; while that shutdown is
// stuck, a second signal must kill the process the default way, at once. An
// operator (or a supervisor escalating) who signals twice means it.
//
// The shutdown is held up by a client that connected to the ops port and
// never finished its request: the server waits about five seconds for such
// a connection before giving up on it. The second signal has to end the
// process long before that.
func TestSecondSignalKillsDuringAHungShutdown(t *testing.T) {
	for _, second := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(second.String(), func(t *testing.T) {
			p := serve(t, t.TempDir())
			conn, err := net.Dial("tcp", p.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := conn.Write([]byte("GET /healthz HTTP/1.1\r\nHost: x\r\n")); err != nil { // no end of headers
				t.Fatal(err)
			}
			// The shutdown only waits for a connection the server has
			// accepted; one still in the kernel's queue is dropped with the
			// listener. Connections are accepted in order, so an answer on
			// a later one says the stuck one is in the server's hands.
			resp, err := (&http.Client{Timeout: deadline}).Get("http://" + p.addr + "/healthz")
			if err != nil {
				t.Fatalf("GET /healthz: %v\n%s", err, p.logs.String())
			}
			_ = resp.Body.Close()

			if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			p.logs.waitFor(t, "shutdown requested")
			select {
			case err := <-p.exited:
				t.Fatalf("the shutdown was not held up by the open connection (%v); the test proves nothing:\n%s", err, p.logs.String())
			default:
			}

			// The handler of the first signal is uninstalled a moment after
			// it fired, so the second signal is repeated until one lands.
			const within = 3 * time.Second
			start := time.Now()
			resend := time.NewTicker(20 * time.Millisecond)
			defer resend.Stop()
			limit := time.After(within)
			var waitErr error
			for exited := false; !exited; {
				select {
				case waitErr = <-p.exited:
					exited = true
				case <-resend.C:
					_ = p.cmd.Process.Signal(second)
				case <-limit:
					t.Fatalf("still running %s after the second signal:\n%s", within, p.logs.String())
				}
			}
			status, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
			if !ok || !status.Signaled() || status.Signal() != second {
				t.Fatalf("the process was not killed by %v (after %s): %v\n%s",
					second, time.Since(start).Round(time.Millisecond), waitErr, p.logs.String())
			}
			if p.logs.record("ghmirror stopped") != nil {
				t.Fatalf("the graceful shutdown completed; the second signal did nothing:\n%s", p.logs.String())
			}
		})
	}
}
