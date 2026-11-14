package githttp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// openPost starts an upload-pack POST on a raw connection: the headers and
// the first bytes of a body that is declared longer.
func (e *env) openPost(declared int, sent string) net.Conn {
	e.t.Helper()
	conn, err := net.Dial("tcp", e.srv.Listener.Addr().String())
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST /Acme/Widget.git/git-upload-pack HTTP/1.1\r\nHost: mirror\r\n"+
		"Content-Type: %s\r\nContent-Length: %d\r\n\r\n%s", contentTypeRequest, declared, sent)
	if err != nil {
		e.t.Fatal(err)
	}
	return conn
}

func statusOf(t *testing.T, conn net.Conn) int {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response on the stalled connection: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// A client that declares a request body and does not send it holds no
// concurrency slot and no git child: with a single slot, and such a client
// connected, everybody else still clones.
func TestStalledUploadHoldsNoSlot(t *testing.T) {
	e := newEnv(t, Options{MaxConcurrent: 1})
	arrived := make(chan struct{}, 8)
	e.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.ContentLength == 1000 {
			arrived <- struct{}{}
		}
		e.h.ServeHTTP(w, r)
	})
	for range 3 {
		e.openPost(1000, "0032want ")
		<-arrived
	}
	for _, version := range []string{"0", "2"} {
		dir := e.clone(version, e.url("Acme/Widget.git"))
		if got, want := e.refs(dir), e.upstreamRefs(); got != want {
			t.Fatalf("protocol %s: clone beside stalled uploads:\n%s", version, got)
		}
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPack.WithLabelValues("busy")); n != 0 {
		t.Errorf("%v requests were turned away", n)
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPackInFlight); n != 0 {
		t.Errorf("in flight = %v with only stalled uploads connected", n)
	}
}

// A body that stops arriving, or arrives too slowly to ever finish, ends
// the request with 408 instead of occupying the server.
func TestUploadBodyDeadlines(t *testing.T) {
	t.Run("stalled", func(t *testing.T) {
		e := newEnv(t, Options{BodyStallTimeout: 200 * time.Millisecond})
		if got := statusOf(t, e.openPost(1000, "0032want ")); got != http.StatusRequestTimeout {
			t.Fatalf("status %d, want 408", got)
		}
	})
	t.Run("trickling", func(t *testing.T) {
		e := newEnv(t, Options{BodyStallTimeout: time.Minute, BodyTimeout: 300 * time.Millisecond})
		conn := e.openPost(1<<20, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { // one byte at a time: never stalled, never done
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if _, err := conn.Write([]byte("0")); err != nil {
						return
					}
				}
			}
		}()
		if got := statusOf(t, conn); got != http.StatusRequestTimeout {
			t.Fatalf("status %d, want 408", got)
		}
	})
}

// A request body too large for memory is spooled to the temporary
// directory and removed when the request is over.
func TestLargeBodyIsSpooledAndRemoved(t *testing.T) {
	tmp := t.TempDir()
	e := newEnv(t, Options{TmpDir: tmp})
	// A valid ls-refs request padded with flush packets past spoolMemory.
	body := append(lsRefs(), bytes.Repeat([]byte("0000"), spoolMemory/4+1)...)
	resp, text := postAll(context.Background(), t, e.url("Acme/Widget.git/git-upload-pack"), body,
		map[string]string{"Git-Protocol": "version=2"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(text, "refs/heads/main") {
		t.Fatalf("spooled request: %d %q", resp.StatusCode, text)
	}
	left, err := os.ReadDir(tmp)
	if err != nil || len(left) != 0 {
		t.Fatalf("temporary files left behind: %v, %v", left, err)
	}
}

// deadlineWriter records the write deadlines a handler sets.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

// Every write of a pack renews a deadline, so a client that stops reading
// fails the transfer instead of holding a slot.
func TestStreamRenewsWriteDeadline(t *testing.T) {
	w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	out := &streamWriter{w: w, rc: http.NewResponseController(w)}
	before := time.Now()
	for range 3 {
		if _, err := out.Write([]byte("pack")); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.deadlines) != 3 {
		t.Fatalf("%d deadlines set for 3 writes", len(w.deadlines))
	}
	for _, d := range w.deadlines {
		if d.Before(before.Add(writeStallTimeout)) || d.After(time.Now().Add(writeStallTimeout)) {
			t.Errorf("deadline %v is not %v from the write", d.Sub(before), writeStallTimeout)
		}
	}
}

// upload-pack is told to serve exactly the directory it is given and to
// treat everything after the options as a path.
func TestUploadPackArgs(t *testing.T) {
	for _, advertise := range []bool{false, true} {
		args := uploadPackArgs("/data/repos/1.git", advertise)
		if args[0] != "upload-pack" || !slices.Contains(args, "--strict") || !slices.Contains(args, "--stateless-rpc") ||
			slices.Contains(args, "--http-backend-info-refs") != advertise {
			t.Errorf("args = %v", args)
		}
		if n := len(args); args[n-2] != "--end-of-options" || args[n-1] != "/data/repos/1.git" {
			t.Errorf("the directory is not the only thing after the options: %v", args)
		}
	}
}
