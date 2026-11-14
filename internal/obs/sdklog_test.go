package obs_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/obs"
)

// captured decodes every line of buf, failing on one that is not JSON.
func captured(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		recs = append(recs, rec)
	}
	return recs
}

// What the SDK and the std log package would print as plain lines arrives
// as WARN records, at most one a minute, with the count of dropped ones.
func TestCaptureLibraryLogsRoutesAndRateLimits(t *testing.T) {
	flags, prefix, out := log.Flags(), log.Prefix(), log.Writer()
	handler := otel.GetErrorHandler()
	t.Cleanup(func() {
		log.SetFlags(flags)
		log.SetPrefix(prefix)
		log.SetOutput(out)
		otel.SetErrorHandler(handler)
	})
	var buf bytes.Buffer
	clk := clock.NewFake(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	obs.CaptureLibraryLogs(obs.NewLogger(&buf, slog.LevelInfo), clk.Now)

	otel.Handle(errors.New("traces export: connection refused"))
	for range 5 {
		otel.Handle(errors.New("traces export: connection refused"))
	}
	log.Print("something a dependency printed")
	recs := captured(t, &buf)
	if len(recs) != 1 {
		t.Fatalf("%d records within the interval, want 1:\n%s", len(recs), buf.String())
	}
	if r := recs[0]; r["level"] != "WARN" || r["msg"] != obs.LibraryLogMessage ||
		r["error"] != "traces export: connection refused" || r["suppressed"] != float64(0) {
		t.Errorf("first record = %v", r)
	}

	clk.Advance(obs.LibraryLogInterval)
	log.Print("something a dependency printed")
	otel.Handle(errors.New("dropped"))
	recs = captured(t, &buf)
	if len(recs) != 2 {
		t.Fatalf("%d records after the interval, want 2:\n%s", len(recs), buf.String())
	}
	if r := recs[1]; r["level"] != "WARN" || r["msg"] != "library log output" ||
		r["error"] != "something a dependency printed" || r["suppressed"] != float64(6) {
		t.Errorf("second record = %v", r)
	}

	// A nil error is not a record.
	clk.Advance(obs.LibraryLogInterval)
	otel.Handle(nil)
	if recs = captured(t, &buf); len(recs) != 2 {
		t.Errorf("a nil error was logged:\n%s", buf.String())
	}
}
