package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestParseLevel(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want slog.Level
	}{
		{"debug", slog.LevelDebug}, {"info", slog.LevelInfo}, {"warn", slog.LevelWarn}, {"warning", slog.LevelWarn},
		{"error", slog.LevelError}, {" INFO ", slog.LevelInfo}, {"Debug", slog.LevelDebug},
	} {
		if got, err := ParseLevel(tt.in); err != nil || got != tt.want {
			t.Errorf("ParseLevel(%q) = %v, %v", tt.in, got, err)
		}
	}
	for _, in := range []string{"", "trace", "fatal", "4"} {
		if _, err := ParseLevel(in); err == nil {
			t.Errorf("ParseLevel(%q) accepted", in)
		}
	}
}

func decode(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

func TestLoggerIsJSONWithTraceID(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(&buf, slog.LevelInfo)
	tracing := NewTracing(tracetest.NewInMemoryExporter(), "test")
	defer func() { _ = tracing.Shutdown(context.Background()) }()
	ctx, span := tracing.Tracer().Start(context.Background(), "op")
	traceID := span.SpanContext().TraceID().String()

	log.DebugContext(ctx, "below the level")
	log.InfoContext(context.Background(), "outside a span", "repo_id", 7)
	log.InfoContext(ctx, "inside a span", "repo_id", 7)
	log.With("cycle_id", "c1").WithGroup("git").WarnContext(ctx, "derived logger", "command", "fetch")
	span.End()

	recs := decode(t, &buf)
	if len(recs) != 3 {
		t.Fatalf("got %d records, want 3 (debug is filtered):\n%s", len(recs), buf.String())
	}
	if _, has := recs[0]["trace_id"]; has || recs[0]["msg"] != "outside a span" || recs[0]["repo_id"] != float64(7) {
		t.Errorf("record outside a span = %v", recs[0])
	}
	if recs[1]["trace_id"] != traceID || recs[1]["level"] != "INFO" {
		t.Errorf("record inside a span = %v, want trace_id %s", recs[1], traceID)
	}
	// Derived loggers keep the decoration.
	git, _ := recs[2]["git"].(map[string]any)
	if recs[2]["cycle_id"] != "c1" || git["command"] != "fetch" || git["trace_id"] != traceID {
		t.Errorf("record of a derived logger = %v", recs[2])
	}

	Discard().Error("goes nowhere")
	if !NewTraceHandler(slog.NewJSONHandler(io.Discard, nil)).Enabled(ctx, slog.LevelError) {
		t.Error("Enabled does not delegate")
	}
}

func TestMetricsCatalog(t *testing.T) {
	m := NewMetrics()
	if err := m.Err(); err != nil {
		t.Fatal(err)
	}
	list := m.List()
	if len(list) == 0 {
		t.Fatal("no metrics registered")
	}
	// A colliding definition is reported, not fatal, and not catalogued.
	m.counter("ghmirror_snapshot_appends_total", "Duplicate.")
	if m.Err() == nil || len(m.List()) != len(list) {
		t.Fatalf("duplicate registration: err=%v, %d metrics", m.Err(), len(m.List()))
	}
	m = NewMetrics()
	name := regexp.MustCompile(`^ghmirror_[a-z0-9_]+$`)
	seen := map[string]bool{}
	for _, info := range list {
		if !name.MatchString(info.Name) || seen[info.Name] {
			t.Errorf("bad or duplicate metric name %q", info.Name)
		}
		seen[info.Name] = true
		if info.Help == "" || !strings.HasSuffix(info.Help, ".") {
			t.Errorf("%s: help %q should be a sentence", info.Name, info.Help)
		}
		if info.Type == "counter" && !strings.HasSuffix(info.Name, "_total") {
			t.Errorf("counter %s does not end in _total", info.Name)
		}
	}
	if !slices.IsSortedFunc(list, func(a, b MetricInfo) int { return strings.Compare(a.Name, b.Name) }) {
		t.Error("List is not sorted")
	}
	if got := Catalog(); len(got) != len(list) {
		t.Errorf("Catalog has %d entries, List %d", len(got), len(list))
	}

	// Everything in the catalog is really on the registry, and nothing else.
	m.GitCommandDuration.WithLabelValues("fetch", "ok").Observe(1)
	m.RefChanges.WithLabelValues("create").Inc()
	m.ArchiveRefsCreated.Inc()
	m.ArchiveRefsExpired.Inc()
	m.ReclaimedBytes.Add(10)
	m.SnapshotAppends.Inc()
	m.RecoveredFiles.WithLabelValues("lock").Inc()
	m.Maintenance.WithLabelValues("ok").Inc()
	m.touchHTTP()
	m.Writer.Set(1)
	touchSync(m)
	touchLFS(m)
	touchArchive(m)
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != len(list) {
		t.Fatalf("registry has %d families, catalog %d", len(families), len(list))
	}
	for _, f := range families {
		if !seen[f.GetName()] {
			t.Errorf("%s is registered but not in the catalog", f.GetName())
		}
	}
}

// docs/observability.md lists exactly the metrics the code registers, with
// the same type, labels and help.
func TestMetricsAreDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/observability.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile("(?m)^\\| `(ghmirror_[a-z0-9_]+)` \\| ([a-z]+) \\|([^|]*)\\| ([^|]+) \\|$")
	documented := map[string]string{}
	for _, m := range row.FindAllStringSubmatch(string(doc), -1) {
		labels := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(m[3]), "`", ""), ", ", ",")
		documented[m[1]] = fmt.Sprintf("%s|%s|%s", m[2], labels, strings.TrimSpace(m[4]))
	}
	for _, info := range Catalog() {
		want := fmt.Sprintf("%s|%s|%s", info.Type, strings.Join(info.Labels, ","), info.Help)
		got, ok := documented[info.Name]
		switch {
		case !ok:
			t.Errorf("%s is not documented in docs/observability.md", info.Name)
		case got != want:
			t.Errorf("%s is documented as\n  %s\nbut registered as\n  %s", info.Name, got, want)
		}
		delete(documented, info.Name)
	}
	for name := range documented {
		t.Errorf("docs/observability.md documents %s, which is not registered", name)
	}
}

func TestRequestInfo(t *testing.T) {
	SetSubject(context.Background(), "nobody") // no holder: a no-op
	ctx, info := WithRequestInfo(context.Background())
	if info.Subject() != "" {
		t.Fatal("fresh RequestInfo has a subject")
	}
	SetSubject(ctx, "user-1")
	if info.Subject() != "user-1" {
		t.Fatalf("Subject = %q", info.Subject())
	}
}

func TestTracingDisabledByDefault(t *testing.T) {
	t.Setenv(endpointEnv, "")
	tr, err := SetupTracing(context.Background(), "v1")
	if err != nil || tr.Enabled {
		t.Fatalf("SetupTracing without an endpoint = %+v, %v", tr, err)
	}
	_, span := tr.Tracer().Start(context.Background(), "op")
	if span.IsRecording() || span.SpanContext().IsValid() {
		t.Fatal("the no-op provider records spans")
	}
	span.End()
	if err := tr.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := tr.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTracingExportsOverOTLP(t *testing.T) {
	var posts atomic.Int32
	var body atomic.Value
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/traces" {
			data, _ := io.ReadAll(r.Body)
			body.Store(data)
			posts.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()
	t.Setenv(endpointEnv, collector.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "none")

	tr, err := SetupTracing(context.Background(), "v1.2.3")
	if err != nil || !tr.Enabled {
		t.Fatalf("SetupTracing = %+v, %v", tr, err)
	}
	_, span := tr.Tracer().Start(context.Background(), "repository sync")
	if !span.IsRecording() {
		t.Fatal("span is not recording")
	}
	span.End()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := tr.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if posts.Load() == 0 {
		t.Fatal("no spans reached the OTLP endpoint")
	}
	data, _ := body.Load().([]byte)
	for _, want := range []string{"repository sync", "ghmirror", "v1.2.3"} {
		if !bytes.Contains(data, []byte(want)) {
			t.Errorf("export does not contain %q", want)
		}
	}
}
