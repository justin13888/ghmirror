//go:build unix

package cli

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/justin13888/ghmirror/internal/obs"
)

// errorLogged reports whether an ERROR record's error field contains want.
func errorLogged(t *testing.T, stream, want string) bool {
	t.Helper()
	for _, rec := range logRecords(t, stream) {
		text, _ := rec["error"].(string)
		if rec["level"] == "ERROR" && strings.Contains(text, want) {
			return true
		}
	}
	return false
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
		wire    func(context.Context, *Components) error
		tweak   func(*App)
		want    string // in an ERROR log record
	}{
		{name: "wiring fails", want: "startup: boom",
			wire: func(context.Context, *Components) error { return boom }},
		{name: "a service fails", want: "http server: boom",
			wire: func(_ context.Context, c *Components) error {
				c.Add(Service{Name: "http server", Run: func(context.Context) error { return boom }})
				return nil
			}},
		{name: "a service does not start", want: "start http server: boom",
			wire: func(_ context.Context, c *Components) error {
				c.Add(Service{
					Name: "http server", Start: func(context.Context) error { return boom },
					Run: func(context.Context) error { return errors.New("Run was called although Start failed") },
				})
				return nil
			}},
		{name: "the ops port is taken", want: "start ops server",
			environ: func(dir string) []string { return serveEnviron(dir, "GHM_OPS_ADDR="+taken.Addr().String()) }},
		{name: "the data directory is a file", want: "startup: datadir",
			environ: func(string) []string { return serveEnviron(notADir) }},
		{name: "tracing cannot be set up", want: "collector misconfigured",
			tweak: func(a *App) {
				a.setupTracing = func(context.Context, string) (*obs.Tracing, error) {
					return nil, errors.New("collector misconfigured")
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			environ := serveEnviron(dir)
			if tt.environ != nil {
				environ = tt.environ(dir)
			}
			s := startServe(t, environ, tt.wire, tt.tweak)
			if code := s.wait(); code != ExitFailure {
				t.Fatalf("exit code = %d, want %d\n%s", code, ExitFailure, s.stderr.String())
			}
			// stderr stays a JSON log stream, and names the failure.
			if !errorLogged(t, s.stderr.String(), tt.want) {
				t.Errorf("no ERROR record mentions %q:\n%s", tt.want, s.stderr.String())
			}
			// Every service stopped, so the lock is not left held.
			if _, err := os.Stat(filepath.Join(dir, ".ghmirror")); err == nil && !lockFree(t, dir) {
				t.Error("the writer lock is still held after a failed serve")
			}
		})
	}
}

// When a service does not stop within the grace period, serve exits
// non-zero without releasing anything that service may still be using:
// the writer lock stays held and the state DB open until the process is
// gone. Releasing the lock would let a second process become the writer
// and run recovery, which deletes the lock files of git children this
// process still has.
func TestShutdownDeadlineKeepsTheWriterLock(t *testing.T) {
	const grace = 17 * time.Second
	dir := t.TempDir()
	graceOver := make(chan time.Time)
	release := make(chan struct{})
	defer close(release)
	stuck := make(chan struct{})
	onCloseRan := false
	s := startServe(t, serveEnviron(dir), func(_ context.Context, c *Components) error {
		c.AddWriter(Service{Name: "scheduler", Run: func(ctx context.Context) error {
			<-ctx.Done()
			close(stuck) // told to stop, and does not
			<-release
			return nil
		}})
		c.OnClose("probe", func(context.Context) error { onCloseRan = true; return nil })
		return nil
	}, func(a *App) {
		a.shutdownTimeout = grace
		a.after = afterFunc(map[time.Duration]<-chan time.Time{grace: graceOver})
	})
	c := s.components()
	s.stderr.waitFor(t, `"msg":"all services started"`)
	s.cancel()
	<-stuck
	fire(t, s, graceOver)
	if code := s.wait(); code != ExitFailure {
		t.Fatalf("exit code = %d, want %d\n%s", code, ExitFailure, s.stderr.String())
	}
	if !errorLogged(t, s.stderr.String(), "scheduler did not stop within 17s") {
		t.Errorf("the deadline is not logged:\n%s", s.stderr.String())
	}
	if !hasLog(logRecords(t, s.stderr.String()), "ERROR", "keeping the writer lock and the state DB open until the process exits") {
		t.Errorf("keeping the lock is not logged:\n%s", s.stderr.String())
	}
	if lockFree(t, dir) || !c.Lock.Held() {
		t.Fatal("the writer lock was released while a writer service was still running")
	}
	if err := c.State.Ping(context.Background()); err != nil {
		t.Fatalf("the state DB was closed under a running service: %v", err)
	}
	if onCloseRan {
		t.Fatal("OnClose functions ran while a service was still running")
	}
}

// blockingExporter is an OTLP collector that accepts connections and never
// answers: every export and the shutdown hang until their context ends.
type blockingExporter struct{}

func (blockingExporter) ExportSpans(ctx context.Context, _ []sdktrace.ReadOnlySpan) error {
	<-ctx.Done()
	return ctx.Err()
}

func (blockingExporter) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// A collector that is slow or gone must not turn a clean shutdown into a
// failure, nor hold it up for longer than the flush budget.
func TestTraceFlushFailureIsOnlyAWarning(t *testing.T) {
	dir := t.TempDir()
	s := startServe(t, serveEnviron(dir), func(ctx context.Context, c *Components) error {
		_, span := c.Tracing.Tracer().Start(ctx, "startup")
		span.End() // something to flush
		return nil
	}, func(a *App) {
		a.setupTracing = func(_ context.Context, version string) (*obs.Tracing, error) {
			return obs.NewTracing(blockingExporter{}, version), nil
		}
		a.traceTimeout = 50 * time.Millisecond
	})
	s.components()
	s.stderr.waitFor(t, `"msg":"all services started"`)
	s.cancel()
	// Without a budget the flush would wait on the exporter for ever and
	// this would time out.
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit code = %d, want %d: a failed trace flush must not fail the shutdown\n%s", code, ExitOK, s.stderr.String())
	}
	recs := logRecords(t, s.stderr.String())
	if !hasLog(recs, "WARN", "trace flush failed") || hasLog(recs, "ERROR", "") || !hasLog(recs, "INFO", "ghmirror stopped") {
		t.Errorf("logs:\n%s", s.stderr.String())
	}
	if !lockFree(t, dir) {
		t.Error("the writer lock is still held")
	}
	if defaultTraceTimeout > 2*time.Second {
		t.Errorf("the default trace flush budget is %s; keep it at 2s or less", defaultTraceTimeout)
	}
}
