package obs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func opsGet(t *testing.T, h http.Handler, method, path string) (int, http.Header, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code, rec.Header(), rec.Body.String()
}

func TestOpsRoutes(t *testing.T) {
	m := NewMetrics()
	m.SnapshotAppends.Add(3)
	m.GitCommandDuration.WithLabelValues("fetch", "ok").Observe(0.2)
	s := NewOpsServer(OpsOptions{Metrics: m})
	h := s.Handler()

	code, hdr, body := opsGet(t, h, http.MethodGet, HealthPath)
	if code != http.StatusOK || body != "ok\n" || hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("healthz = %d %q %v", code, body, hdr)
	}
	if code, _, _ := opsGet(t, h, http.MethodHead, HealthPath); code != http.StatusOK {
		t.Errorf("HEAD healthz = %d", code)
	}

	// No checks registered: ready, with an empty (not null) list.
	code, hdr, body = opsGet(t, h, http.MethodGet, ReadyPath)
	if code != http.StatusOK || strings.TrimSpace(body) != `{"status":"ready","checks":[]}` || hdr.Get("Content-Type") != "application/json" {
		t.Errorf("readyz = %d %q %v", code, body, hdr)
	}

	code, _, body = opsGet(t, h, http.MethodGet, MetricsPath)
	if code != http.StatusOK {
		t.Fatalf("metrics = %d", code)
	}
	for _, want := range []string{
		"ghmirror_snapshot_appends_total 3",
		"# TYPE ghmirror_git_command_duration_seconds histogram",
		"go_goroutines ",
		"process_start_time_seconds ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}

	// Nothing else exists on the ops port, whatever the method.
	for _, path := range []string{
		"/", "/healthz/", "/readyz/x", "/metrics/", "/metricsx", "/debug/pprof/", "/debug/vars",
		"//healthz", "/healthz/../metrics", "/HEALTHZ", "/favicon.ico",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if code, _, _ := opsGet(t, h, method, path); code != http.StatusNotFound {
				t.Errorf("%s %s = %d, want 404", method, path, code)
			}
		}
	}
	for _, path := range []string{HealthPath, ReadyPath, MetricsPath} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			code, hdr, _ := opsGet(t, h, method, path)
			if code != http.StatusMethodNotAllowed || hdr.Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s = %d (Allow %q), want 405", method, path, code, hdr.Get("Allow"))
			}
		}
	}

	// A server built without metrics still serves the runtime collectors.
	if code, _, body := opsGet(t, NewOpsServer(OpsOptions{}).Handler(), http.MethodGet, MetricsPath); code != http.StatusOK || !strings.Contains(body, "go_goroutines") {
		t.Errorf("metrics without a registry = %d", code)
	}
}

func TestReadinessFlips(t *testing.T) {
	var dbDown atomic.Bool
	r := NewReadiness()
	r.Register("state", func(context.Context) error {
		if dbDown.Load() {
			return errors.New("database is locked")
		}
		return nil
	})
	r.Register("listener", func(context.Context) error { return errors.New("not listening yet") })
	h := NewOpsServer(OpsOptions{Readiness: r}).Handler()

	decode := func(body string) readyBody {
		t.Helper()
		var b readyBody
		if err := json.Unmarshal([]byte(body), &b); err != nil {
			t.Fatalf("readyz body %q: %v", body, err)
		}
		return b
	}

	code, _, body := opsGet(t, h, http.MethodGet, ReadyPath)
	got := decode(body)
	want := []CheckResult{{Name: "state", OK: true}, {Name: "listener", Error: "not listening yet"}}
	if code != http.StatusServiceUnavailable || got.Status != "unavailable" || len(got.Checks) != 2 || got.Checks[0] != want[0] || got.Checks[1] != want[1] {
		t.Fatalf("readyz with a failing check = %d %+v", code, got)
	}

	// Re-registering a name replaces the check and keeps its position.
	r.Register("listener", func(context.Context) error { return nil })
	if names := r.Names(); len(names) != 2 || names[0] != "state" || names[1] != "listener" {
		t.Fatalf("Names = %v", names)
	}
	if code, _, body = opsGet(t, h, http.MethodGet, ReadyPath); code != http.StatusOK || decode(body).Status != "ready" {
		t.Fatalf("readyz with passing checks = %d %s", code, body)
	}

	// It flips back as soon as a check fails, and health is unaffected.
	dbDown.Store(true)
	code, _, body = opsGet(t, h, http.MethodGet, ReadyPath)
	if got = decode(body); code != http.StatusServiceUnavailable || got.Checks[0].Error != "database is locked" || !got.Checks[1].OK {
		t.Fatalf("readyz after the check started failing = %d %+v", code, got)
	}
	if code, _, _ := opsGet(t, h, http.MethodGet, HealthPath); code != http.StatusOK {
		t.Fatalf("healthz while not ready = %d", code)
	}
	dbDown.Store(false)
	if code, _, _ = opsGet(t, h, http.MethodGet, ReadyPath); code != http.StatusOK {
		t.Fatalf("readyz after recovery = %d", code)
	}
}

// A check that hangs, even one that ignores its context, fails the probe at
// the timeout instead of holding it. synctest's clock reaches the timeout only
// once the healthy check has answered, however busy the machine is.
func TestReadinessCheckTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 20 * time.Millisecond
		release := make(chan struct{})
		defer close(release)
		r := &Readiness{Timeout: timeout}
		r.Register("hung", func(context.Context) error { <-release; return nil })
		r.Register("fine", func(context.Context) error { return nil })
		start := time.Now()
		results, ok := r.Check(context.Background())
		if ok || results[0].OK || results[0].Error != context.DeadlineExceeded.Error() || !results[1].OK {
			t.Fatalf("Check = %+v, %v", results, ok)
		}
		if took := time.Since(start); took != timeout {
			t.Fatalf("the probe was held for %v, want the timeout, %v", took, timeout)
		}
	})
	if _, ok := new(Readiness).Check(context.Background()); !ok {
		t.Fatal("the zero Readiness is not ready")
	}
}

func TestOpsServerServesAndShutsDown(t *testing.T) {
	s := NewOpsServer(OpsOptions{Addr: "127.0.0.1:0", Metrics: NewMetrics()})
	if s.Addr() != "" {
		t.Fatalf("Addr before Listen = %q", s.Addr())
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Listen(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()

	// The listener accepts from the moment Listen returned.
	base := "http://" + s.Addr()
	for path, want := range map[string]int{HealthPath: 200, ReadyPath: 200, MetricsPath: 200, "/nope": 404} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve after cancel: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after its context was cancelled")
	}
	if _, err := net.DialTimeout("tcp", s.Addr(), time.Second); err == nil {
		t.Fatal("the ops port still accepts connections after shutdown")
	}
}

func TestOpsServerListenErrors(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()

	// Serve listens itself when Listen was not called, and reports failure.
	s := NewOpsServer(OpsOptions{Addr: taken.Addr().String()})
	if err := s.Serve(context.Background()); err == nil || !strings.Contains(err.Error(), "listen on") {
		t.Fatalf("Serve on a taken port: %v", err)
	}

	// A listener closed under the server is an error, not a clean stop.
	s = NewOpsServer(OpsOptions{Addr: "127.0.0.1:0"})
	if err := s.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	_ = s.ln.Close()
	s.mu.Unlock()
	if err := s.Serve(context.Background()); err == nil {
		t.Fatal("Serve returned nil although its listener was closed")
	}

	// Serve without Listen works end to end.
	s = NewOpsServer(OpsOptions{Addr: "127.0.0.1:0"})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx) }()
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Serve without Listen: %v", err)
	}
}
