//go:build e2e && unix

package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A collector that is gone must not break the log stream: with an OTLP
// endpoint nothing listens on, the binary works, and every line it writes
// to stderr is still one JSON object (docs/observability.md, Logs). The
// OpenTelemetry SDK reports a failed export through its own handler, which
// by default prints a plain line.
func TestServeStderrIsJSONWhenTheCollectorIsUnreachable(t *testing.T) {
	p := serve(t, t.TempDir(),
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:9", // discard: nothing listens
		"OTEL_BSP_SCHEDULE_DELAY=50",                     // export spans at once, not after 5s
		"OTEL_EXPORTER_OTLP_TIMEOUT=2000",
	)
	// Some work that ends spans: requests on the public port.
	client := &http.Client{Timeout: deadline, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for range 3 {
		resp, err := client.Get("http://" + p.public + "/")
		if err != nil {
			t.Fatalf("GET /: %v\n%s", err, p.logs.String())
		}
		_ = resp.Body.Close()
	}
	// The failed export is reported, by whatever writes it.
	timeout := time.After(deadline)
	for !strings.Contains(p.logs.String(), "connection refused") {
		select {
		case <-p.logs.changed:
		case <-p.logs.ended:
			t.Fatalf("the process exited:\n%s", p.logs.String())
		case <-timeout:
			t.Fatalf("no failed export on stderr within %s:\n%s", deadline, p.logs.String())
		}
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.exited:
		if err != nil {
			t.Errorf("serve after SIGTERM: %v", err)
		}
	case <-time.After(deadline):
		t.Fatalf("serve did not exit within %s of SIGTERM:\n%s", deadline, p.logs.String())
	}
	if code := p.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("exit code = %d: a dead collector must not fail the process\n%s", code, p.logs.String())
	}
	warned := false
	for line := range strings.SplitSeq(p.logs.String(), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Errorf("stderr line is not JSON: %q", line)
			continue
		}
		if rec["msg"] == "opentelemetry error" {
			warned = true
			if rec["level"] != "WARN" {
				t.Errorf("the export failure is logged at %v, want WARN: %s", rec["level"], line)
			}
		}
	}
	if !warned {
		t.Errorf("no `opentelemetry error` record:\n%s", p.logs.String())
	}
}
