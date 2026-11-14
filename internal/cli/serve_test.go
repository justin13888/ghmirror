//go:build unix

package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/state"
)

// serveEnviron is a complete configuration whose App and OIDC values are
// dummies: nothing external is contacted by what this package wires.
func serveEnviron(dataDir string, extra ...string) []string {
	return append([]string{
		"GHM_APP_ID=1",
		"GHM_APP_KEY_FILE=/nonexistent/app.pem",
		"GHM_PUBLIC_URL=https://mirror.example.com",
		"GHM_OIDC_ISSUER=https://id.example.com",
		"GHM_OIDC_CLIENT_ID=ghmirror",
		"GHM_DATA_DIR=" + dataDir,
		"GHM_OPS_ADDR=127.0.0.1:0",
	}, extra...)
}

// serving is one `serve` running in the background of a test.
type serving struct {
	t      *testing.T
	app    *App
	stderr *syncBuffer
	cancel context.CancelFunc
	exit   chan int
	// comps receives the components once wiring is done.
	comps chan *Components
}

// startServe runs `serve` with wire as the integration seam. The returned
// context cancellation stands in for SIGTERM.
func startServe(t *testing.T, environ []string, wire func(context.Context, *Components) error) *serving {
	t.Helper()
	s := &serving{t: t, stderr: newSyncBuffer(), exit: make(chan int, 1), comps: make(chan *Components, 1)}
	s.app = newApp([]string{"ghmirror", "serve"}, strings.NewReader(""), io.Discard, s.stderr, environ)
	s.app.wireServe = func(ctx context.Context, c *Components) error {
		if wire != nil {
			if err := wire(ctx, c); err != nil {
				return err
			}
		}
		s.comps <- c
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	t.Cleanup(cancel)
	go func() { s.exit <- s.app.Run(ctx) }()
	return s
}

// wait returns the exit code.
func (s *serving) wait() int {
	s.t.Helper()
	select {
	case code := <-s.exit:
		return code
	case <-time.After(waitTimeout):
		s.t.Fatalf("serve did not exit:\n%s", s.stderr.String())
		return -1
	}
}

// components waits until serve has built and wired everything.
func (s *serving) components() *Components {
	s.t.Helper()
	select {
	case c := <-s.comps:
		return c
	case code := <-s.exit:
		s.t.Fatalf("serve exited with %d during startup:\n%s", code, s.stderr.String())
	case <-time.After(waitTimeout):
		s.t.Fatalf("serve did not finish starting:\n%s", s.stderr.String())
	}
	return nil
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func TestServeLifecycleAsWriter(t *testing.T) {
	dir := t.TempDir()
	// A leftover of an interrupted repository creation, for startup
	// recovery to sweep.
	leftover := filepath.Join(dir, "repos", "5.git.tmp")
	if err := os.MkdirAll(leftover, 0o750); err != nil {
		t.Fatal(err)
	}
	ev := &events{}
	sched, retention, web := newFake(ev, "scheduler"), newFake(ev, "retention"), newFake(ev, "http server")
	var listenerDown atomic.Bool
	s := startServe(t, serveEnviron(dir), func(_ context.Context, c *Components) error {
		if !c.AddWriter(sched.service()) || !c.AddWriter(retention.service()) {
			return errors.New("the writer was refused a writer service")
		}
		c.Add(web.service())
		c.Readiness.Register(PublicListenerReadyCheck, func(context.Context) error {
			if listenerDown.Load() {
				return errors.New("not accepting")
			}
			return nil
		})
		return nil
	})
	c := s.components()
	<-web.running

	if !c.Writer() || c.State.ReadOnly() || c.Mirrors.ReadOnly() || c.Git == nil || c.Tracing == nil || c.Metrics == nil || c.Clock == nil {
		t.Fatalf("components of the writer: writer=%v state ro=%v mirrors ro=%v", c.Writer(), c.State.ReadOnly(), c.Mirrors.ReadOnly())
	}
	if got, want := c.Services(), []string{"ops server", "scheduler", "retention", "http server"}; !slices.Equal(got, want) {
		t.Fatalf("services = %v, want %v", got, want)
	}
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup recovery left %s (%v)", leftover, err)
	}
	// This process is the single writer.
	if _, err := c.Layout.Lock(); !errors.Is(err, datadir.ErrLocked) {
		t.Fatalf("a second lock on the data directory: %v", err)
	}

	base := "http://" + c.Ops.Addr()
	if code, body := get(t, base+"/healthz"); code != 200 || body != "ok\n" {
		t.Errorf("healthz = %d %q", code, body)
	}
	code, body := get(t, base+"/readyz")
	if code != 200 || !strings.Contains(body, `{"name":"state_db","ok":true}`) || !strings.Contains(body, `{"name":"public_listener","ok":true}`) {
		t.Errorf("readyz = %d %s", code, body)
	}
	listenerDown.Store(true)
	if code, body = get(t, base+"/readyz"); code != 503 || !strings.Contains(body, `"error":"not accepting"`) {
		t.Errorf("readyz with the listener down = %d %s", code, body)
	}
	if code, body = get(t, base+"/metrics"); code != 200 || !strings.Contains(body, "ghmirror_git_command_duration_seconds") || !strings.Contains(body, "go_goroutines") {
		t.Errorf("metrics = %d, %d bytes", code, len(body))
	}
	if code, _ = get(t, base+"/"); code != 404 {
		t.Errorf("GET / on the ops port = %d", code)
	}

	s.cancel() // SIGTERM
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit code after a requested shutdown = %d\n%s", code, s.stderr.String())
	}
	want := "start scheduler, start retention, start http server, stop http server, stop retention, stop scheduler"
	if got := ev.String(); got != want {
		t.Fatalf("service events:\n got %s\nwant %s", got, want)
	}
	// Everything is released: the lock is free, the port closed.
	lock, err := c.Layout.Lock()
	if err != nil {
		t.Fatalf("the writer lock is still held after shutdown: %v", err)
	}
	_ = lock.Release()
	if _, err := net.DialTimeout("tcp", c.Ops.Addr(), time.Second); err == nil {
		t.Error("the ops port is still open after shutdown")
	}
	recs := logRecords(t, s.stderr.String())
	for _, msg := range []string{"ghmirror starting", "ops server listening", "starting services", "all services started", "shutdown requested", "ghmirror stopped"} {
		if !hasLog(recs, "INFO", msg) {
			t.Errorf("no INFO log record %q", msg)
		}
	}
	if hasLog(recs, "ERROR", "") || hasLog(recs, "WARN", "") {
		t.Errorf("a clean run logged warnings or errors:\n%s", s.stderr.String())
	}
}

// With the lock held elsewhere serve still serves, read-only, and runs no
// writer service (docs/spec.md section 6).
func TestServeReadOnlyWhenTheLockIsHeld(t *testing.T) {
	dir := t.TempDir()
	layout, err := datadir.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := layout.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()

	// Before the writer has created the state DB there is nothing to serve.
	s := startServe(t, serveEnviron(dir), nil)
	if code := s.wait(); code != ExitFailure || !hasLog(logRecords(t, s.stderr.String()), "ERROR", "startup failed") {
		t.Fatalf("read-only serve without a state DB: exit %d\n%s", code, s.stderr.String())
	}

	writer, err := state.Open(context.Background(), layout.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()

	ev := &events{}
	sched, web := newFake(ev, "scheduler"), newFake(ev, "http server")
	s = startServe(t, serveEnviron(dir), func(_ context.Context, c *Components) error {
		if c.AddWriter(sched.service()) {
			return errors.New("a read-only process was given a writer service")
		}
		c.Add(web.service())
		return nil
	})
	c := s.components()
	<-web.running
	if c.Writer() || c.Lock != nil || !c.State.ReadOnly() || !c.Mirrors.ReadOnly() {
		t.Fatalf("read-only components: writer=%v state ro=%v mirrors ro=%v", c.Writer(), c.State.ReadOnly(), c.Mirrors.ReadOnly())
	}
	if got, want := c.Services(), []string{"ops server", "http server"}; !slices.Equal(got, want) {
		t.Fatalf("services = %v, want %v", got, want)
	}
	if code, body := get(t, "http://"+c.Ops.Addr()+"/readyz"); code != 200 {
		t.Errorf("readyz of a read-only process = %d %s", code, body)
	}
	s.cancel()
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit code = %d\n%s", code, s.stderr.String())
	}
	if got, want := ev.String(), "start http server, stop http server"; got != want {
		t.Fatalf("service events: %s", got)
	}
	if !lock.Held() {
		t.Fatal("the read-only process released the writer's lock")
	}
	recs := logRecords(t, s.stderr.String())
	if !hasLog(recs, "WARN", "serving read-only") || !hasLog(recs, "INFO", "read-only mode: service not started") {
		t.Errorf("read-only mode is not logged clearly:\n%s", s.stderr.String())
	}
}

func TestServeFailuresExitNonZero(t *testing.T) {
	boom := errors.New("boom")
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		environ func(dir string) []string
		wire    func(*testing.T, *serving) func(context.Context, *Components) error
		grace   time.Duration
		want    string // in an ERROR log record
	}{
		{name: "wiring fails", want: "boom",
			wire: func(*testing.T, *serving) func(context.Context, *Components) error {
				return func(context.Context, *Components) error { return boom }
			}},
		{name: "a service fails", want: "http server: boom",
			wire: func(*testing.T, *serving) func(context.Context, *Components) error {
				return func(_ context.Context, c *Components) error {
					c.Add(Service{Name: "http server", Run: func(context.Context) error { return boom }})
					return nil
				}
			}},
		{name: "a service does not start", want: "start http server: boom",
			wire: func(*testing.T, *serving) func(context.Context, *Components) error {
				return func(_ context.Context, c *Components) error {
					c.Add(Service{Name: "http server", Start: func(context.Context) error { return boom },
						Run: func(context.Context) error { return errors.New("Run was called although Start failed") }})
					return nil
				}
			}},
		{name: "a service ignores the shutdown", want: "stuck did not stop within 20ms", grace: 20 * time.Millisecond,
			wire: func(t *testing.T, s *serving) func(context.Context, *Components) error {
				release := make(chan struct{})
				t.Cleanup(func() { close(release) })
				return func(_ context.Context, c *Components) error {
					c.Add(Service{Name: "stuck", Run: func(context.Context) error {
						s.cancel() // the signal arrives once it runs
						<-release
						return nil
					}})
					return nil
				}
			}},
		{name: "the ops port is taken", want: "start ops server",
			environ: func(dir string) []string { return serveEnviron(dir, "GHM_OPS_ADDR="+taken.Addr().String()) }},
		{name: "the data directory is a file", want: "datadir",
			environ: func(string) []string { return serveEnviron(notADir) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			environ := serveEnviron(dir)
			if tt.environ != nil {
				environ = tt.environ(dir)
			}
			s := &serving{t: t, stderr: newSyncBuffer(), exit: make(chan int, 1)}
			s.app = newApp([]string{"ghmirror", "serve"}, nil, io.Discard, s.stderr, environ)
			if tt.wire != nil {
				s.app.wireServe = tt.wire(t, s)
			}
			if tt.grace != 0 {
				s.app.shutdownTimeout = tt.grace
			}
			ctx, cancel := context.WithCancel(context.Background())
			s.cancel = cancel
			defer cancel()
			go func() { s.exit <- s.app.Run(ctx) }()
			if code := s.wait(); code != ExitFailure {
				t.Fatalf("exit code = %d, want %d\n%s", code, ExitFailure, s.stderr.String())
			}
			// stderr stays a JSON log stream, and names the failure.
			found := false
			for _, rec := range logRecords(t, s.stderr.String()) {
				text, _ := rec["error"].(string)
				found = found || (rec["level"] == "ERROR" && strings.Contains(text, tt.want))
			}
			if !found {
				t.Errorf("no ERROR record mentions %q:\n%s", tt.want, s.stderr.String())
			}
			// Whatever went wrong, the lock is not left held.
			if lock, err := datadir.Paths(dir).Lock(); err == nil {
				_ = lock.Release()
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the writer lock after a failed serve: %v", err)
			}
		})
	}
}

// Before the logger exists (the configuration decides its level) a failure
// is one plain line.
func TestServeConfigError(t *testing.T) {
	code, out, errOut := runMain(t, []string{"GHM_DATA_DIR=" + t.TempDir()}, "serve")
	if code != ExitFailure || out != "" || !strings.Contains(errOut, "ghmirror: serve: config: GHM_APP_ID is required; config: GHM_APP_KEY_FILE is required") {
		t.Fatalf("serve without configuration: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	oneLine(t, errOut)
	// No subcommand means serve.
	code, _, again := runMain(t, []string{"GHM_DATA_DIR=" + t.TempDir()})
	if code != ExitFailure || again != errOut {
		t.Fatalf("no subcommand: exit %d, stderr %q", code, again)
	}
}

// A git that is too old stops serve at startup with an actionable message.
func TestServeRefusesOldGit(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\necho 'git version 2.30.2'\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: an executable test double
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	dir := t.TempDir()
	s := startServe(t, serveEnviron(dir), nil)
	if code := s.wait(); code != ExitFailure || !strings.Contains(s.stderr.String(), "git 2.30.2 is too old") {
		t.Fatalf("serve with an old git: exit %d\n%s", code, s.stderr.String())
	}
	if lock, err := datadir.Paths(dir).Lock(); err != nil {
		t.Fatalf("the lock is still held after a failed startup: %v", err)
	} else {
		_ = lock.Release()
	}
}
