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
)

// serveEnviron is a complete configuration whose App and OIDC values are
// dummies: nothing external is contacted by what this package wires. The
// client secret has to be a file with something in it; this one will do.
func serveEnviron(dataDir string, extra ...string) []string {
	return append([]string{
		"GHM_APP_ID=1",
		"GHM_APP_KEY_FILE=/nonexistent/app.pem",
		"GHM_PUBLIC_URL=https://mirror.example.com",
		"GHM_OIDC_ISSUER=https://id.example.com",
		"GHM_OIDC_CLIENT_ID=ghmirror",
		"GHM_OIDC_CLIENT_SECRET_FILE=serve_test.go",
		"GHM_DATA_DIR=" + dataDir,
		"GHM_OPS_ADDR=127.0.0.1:0",
		"GHM_HTTP_ADDR=127.0.0.1:0",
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

// startServe runs `serve` with wire as the integration seam; tweak adjusts
// the App before it runs. Cancelling stands in for SIGTERM.
func startServe(t *testing.T, environ []string, wire func(context.Context, *Components) error, tweak func(*App)) *serving {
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
	if tweak != nil {
		tweak(s.app)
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

// opsURL waits for the ops server and returns its base URL. It is up before
// the components are: that is the point.
func (s *serving) opsURL() string {
	s.t.Helper()
	s.stderr.waitFor(s.t, `"msg":"ops server listening"`)
	for _, rec := range logRecords(s.t, s.stderr.String()) {
		if addr, _ := rec["addr"].(string); rec["msg"] == "ops server listening" && addr != "" {
			return "http://" + addr
		}
	}
	s.t.Fatal("no address in the listening record")
	return ""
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

// afterFunc is a time.After whose channels the test controls for the listed
// durations; every other duration is real.
func afterFunc(timers map[time.Duration]<-chan time.Time) func(time.Duration) <-chan time.Time {
	return func(d time.Duration) <-chan time.Time {
		if ch, ok := timers[d]; ok {
			return ch
		}
		return time.After(d)
	}
}

// lockFree reports whether the writer lock of a data directory can be taken.
func lockFree(t *testing.T, dir string) bool {
	t.Helper()
	lock, err := datadir.Paths(dir).Lock()
	if errors.Is(err, datadir.ErrLocked) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Release()
	return true
}

func TestServeLifecycleAsWriter(t *testing.T) {
	dir := t.TempDir()
	layout, err := datadir.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	// What a killed predecessor leaves behind: a half-created repository
	// for recovery to sweep, and a file in the git TMPDIR.
	leftover := filepath.Join(layout.Repos, "5.git.tmp")
	staleTmp := filepath.Join(layout.Tmp, "tmp_pack_killed")
	if err := os.MkdirAll(leftover, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staleTmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	ev := newEvents()
	sched, retention, web := newFake(ev, "scheduler"), newFake(ev, "retention"), newFake(ev, "http server")
	var listenerDown atomic.Bool
	var closeCtxErr, closePing error
	closed, closeLockHeld := false, false
	var duringRecovery struct {
		health, ready int
		readyBody     string
		leftover      bool
	}
	wire := func(_ context.Context, c *Components) error {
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
		c.OnClose("probe", func(ctx context.Context) error {
			closed, closeCtxErr, closePing, closeLockHeld = true, ctx.Err(), c.State.Ping(ctx), c.Lock.Held()
			return nil
		})
		return nil
	}
	s := startServe(t, serveEnviron(dir), wire, func(a *App) {
		// The ops port answers while recovery is still to run: alive, and
		// not ready.
		a.beforeRecovery = func(c *Components) {
			base := "http://" + c.Ops.Addr()
			duringRecovery.health, _ = get(t, base+"/healthz")
			duringRecovery.ready, duringRecovery.readyBody = get(t, base+"/readyz")
			_, err := os.Stat(leftover)
			duringRecovery.leftover = err == nil
		}
	})
	c := s.components()
	<-web.running
	s.stderr.waitFor(t, `"msg":"all services started"`)

	if d := duringRecovery; d.health != 200 || d.ready != 503 || !strings.Contains(d.readyBody, `{"name":"startup","ok":false,"error":"starting"}`) || !d.leftover {
		t.Fatalf("during startup recovery: healthz %d, readyz %d %s, leftover present %v", d.health, d.ready, d.readyBody, d.leftover)
	}
	if !c.Writer() || c.State.ReadOnly() || c.Mirrors.ReadOnly() || c.Git == nil || c.Tracing == nil || c.Metrics == nil || c.Clock == nil {
		t.Fatalf("components of the writer: writer=%v state ro=%v mirrors ro=%v", c.Writer(), c.State.ReadOnly(), c.Mirrors.ReadOnly())
	}
	if got, want := c.Services(), []string{"ops server", "scheduler", "retention", "http server"}; !slices.Equal(got, want) {
		t.Fatalf("services = %v, want %v", got, want)
	}
	for _, p := range []string{leftover, staleTmp} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("startup left %s behind (%v)", p, err)
		}
	}
	if lockFree(t, dir) {
		t.Fatal("a second process could take the writer lock while serve runs")
	}

	base := "http://" + c.Ops.Addr()
	code, body := get(t, base+"/readyz")
	for _, name := range []string{StartupReadyCheck, StateReadyCheck, PublicListenerReadyCheck} {
		if !strings.Contains(body, `{"name":"`+name+`","ok":true}`) {
			t.Errorf("readyz lacks a passing %s: %s", name, body)
		}
	}
	if code != 200 {
		t.Errorf("readyz = %d %s", code, body)
	}
	listenerDown.Store(true)
	if code, body = get(t, base+"/readyz"); code != 503 || !strings.Contains(body, `"error":"not accepting"`) {
		t.Errorf("readyz with the listener down = %d %s", code, body)
	}
	if code, body = get(t, base+"/metrics"); code != 200 || !strings.Contains(body, "\nghmirror_writer 1\n") || !strings.Contains(body, "go_goroutines") {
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
	// OnClose ran after the services, with a live context although the
	// signal context is long cancelled, and before the state DB was closed
	// and the lock released.
	if !closed || closeCtxErr != nil || closePing != nil || !closeLockHeld {
		t.Errorf("OnClose: ran=%v ctx=%v ping=%v lock held=%v", closed, closeCtxErr, closePing, closeLockHeld)
	}
	// Everything is released: the lock is free, the DB closed, the port too.
	if !lockFree(t, dir) {
		t.Error("the writer lock is still held after shutdown")
	}
	if err := c.State.Ping(context.Background()); err == nil {
		t.Error("the state DB is still open after shutdown")
	}
	if _, err := net.DialTimeout("tcp", c.Ops.Addr(), time.Second); err == nil {
		t.Error("the ops port is still open after shutdown")
	}
	recs := logRecords(t, s.stderr.String())
	for _, msg := range []string{"ghmirror starting", "ops server listening", "startup recovery done", "starting services", "all services started", "shutdown requested", "ghmirror stopped"} {
		if !hasLog(recs, "INFO", msg) {
			t.Errorf("no INFO log record %q", msg)
		}
	}
	if hasLog(recs, "ERROR", "") || hasLog(recs, "WARN", "") {
		t.Errorf("a clean run logged warnings or errors:\n%s", s.stderr.String())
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
	s := startServe(t, serveEnviron(dir), nil, nil)
	if code := s.wait(); code != ExitFailure || !strings.Contains(s.stderr.String(), "git 2.30.2 is too old") {
		t.Fatalf("serve with an old git: exit %d\n%s", code, s.stderr.String())
	}
	if !lockFree(t, dir) {
		t.Fatal("the lock is still held after a failed startup")
	}
}
