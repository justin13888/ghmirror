package server

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// deadlineWriter records the deadlines the server sets on a request.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	read, write []time.Time
}

func (d *deadlineWriter) SetReadDeadline(t time.Time) error {
	d.read = append(d.read, t)
	return nil
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.write = append(d.write, t)
	return nil
}

// Requests that do not stream get a deadline for being read and answered;
// the listener itself has none, because a clone may run for hours.
func TestPageDeadline(t *testing.T) {
	e := newEnv(t)
	for _, target := range []string{"/", "/Acme/Widget/-/tree/main", "/auth/login", "/static/style.css", "/nope"} {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		e.srv.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil))
		if len(w.read) != 1 || len(w.write) != 1 {
			t.Fatalf("%s: %d read and %d write deadlines", target, len(w.read), len(w.write))
		}
		for _, d := range []time.Time{w.read[0], w.write[0]} {
			if d.Before(before.Add(pageTimeout)) || d.After(time.Now().Add(pageTimeout)) {
				t.Errorf("%s: deadline %v from the request, want %v", target, d.Sub(before), pageTimeout)
			}
		}
	}
	// Streaming routes are left to their own stall deadlines.
	for _, target := range []string{
		"/Acme/Widget.git/info/refs?service=git-upload-pack", "/Acme/Widget/-/raw/main/README.md",
		"/Acme/Widget/-/bundle?at=2026-01-01T00:00:10Z",
	} {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		e.srv.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil))
		if len(w.read) != 0 || len(w.write) != 0 {
			t.Errorf("%s: a page deadline on a streaming route", target)
		}
	}
}

// "OPTIONS *" is the one request net/http would answer by itself, around
// the handler. It goes through the handler like any other: refused, with
// the security headers, and counted.
func TestOptionsStarGoesThroughTheHandler(t *testing.T) {
	e := newEnv(t)
	conn, err := net.Dial("tcp", e.http.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := fmt.Fprint(conn, "OPTIONS * HTTP/1.1\r\nHost: mirror\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Content-Security-Policy") != specCSP ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("OPTIONS *: %d %v", resp.StatusCode, resp.Header)
	}
	if !strings.Contains(e.logs.String(), `"method":"OPTIONS"`) {
		t.Error("OPTIONS * was not logged as a request")
	}
}

// The request log names the route, never what was asked for: paths carry
// repository, branch and file names.
func TestRequestLogHasNoPaths(t *testing.T) {
	e := newEnv(t)
	b := e.signIn()
	cred := b.mint()
	for _, target := range []string{
		"/Acme/Widget/-/blob/main/src/main.go?needle=in-the-query", "/Acme/Widget/-/tree/main/src", "/Hidden/Name",
	} {
		b.get(target)
	}
	e.mustGit("", "2", "ls-remote", e.cloneURL("Acme/Widget.git", cred))
	e.raw(http.MethodGet, "/Acme/Widget.git/HEAD", nil)
	logs := e.logs.String()
	if !strings.Contains(logs, `"route":"/{repo}/-/blob/{rev}/{path}"`) {
		t.Fatal("the request log does not name routes")
	}
	for _, private := range []string{"Acme", "Widget", "main.go", "Hidden", "in-the-query", "needle", cred, b.cookie("ghm_session")} {
		if private != "" && strings.Contains(logs, private) {
			t.Errorf("the log contains %q from a request", private)
		}
	}
}
