//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/version"
)

// TestMain lets the test binary double as git's askpass helper, as the
// ghmirror binary does.
func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

// waitTimeout bounds every wait for something another goroutine does.
const waitTimeout = 30 * time.Second

// syncBuffer is an output stream a test can read while the command writes,
// and wait on.
type syncBuffer struct {
	mu      sync.Mutex
	b       bytes.Buffer
	changed chan struct{}
}

func newSyncBuffer() *syncBuffer { return &syncBuffer{changed: make(chan struct{}, 1)} }

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.b.Write(p)
	select {
	case s.changed <- struct{}{}:
	default:
	}
	return n, err
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// waitFor blocks until the output contains want.
func (s *syncBuffer) waitFor(t *testing.T, want string) string {
	t.Helper()
	deadline := time.After(waitTimeout)
	for {
		if out := s.String(); strings.Contains(out, want) {
			return out
		}
		select {
		case <-s.changed:
		case <-deadline:
			t.Fatalf("output never contained %q:\n%s", want, s.String())
		}
	}
}

// logRecords decodes the JSON log lines of a stream, failing on any line
// that is not JSON.
func logRecords(t *testing.T, stream string) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(stream), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("stderr line is not a JSON log record: %q", line)
		}
		recs = append(recs, rec)
	}
	return recs
}

func hasLog(recs []map[string]any, level, msgPart string) bool {
	for _, r := range recs {
		msg, _ := r["msg"].(string)
		if r["level"] == level && strings.Contains(msg, msgPart) {
			return true
		}
	}
	return false
}

// runMain runs one command through the real entry point.
func runMain(t *testing.T, environ []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = Main(append([]string{"ghmirror"}, args...), strings.NewReader(""), &out, &errb, environ)
	return code, out.String(), errb.String()
}

// oneLine asserts the error stream is exactly one "ghmirror: ..." line.
func oneLine(t *testing.T, stderr string) {
	t.Helper()
	if !strings.HasPrefix(stderr, "ghmirror: ") || strings.Count(stderr, "\n") != 1 || !strings.HasSuffix(stderr, "\n") {
		t.Errorf("stderr is not one error line: %q", stderr)
	}
}

func TestHelpAndVersion(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}, {"-help"}} {
		code, out, errOut := runMain(t, nil, args...)
		if code != ExitOK || errOut != "" {
			t.Errorf("%v: exit %d, stderr %q", args, code, errOut)
		}
		for _, c := range commands() {
			if !strings.Contains(out, "  "+c.name) {
				t.Errorf("%v: usage does not list %s", args, c.name)
			}
		}
		if lines := strings.Count(out, "\n"); lines > 20 {
			t.Errorf("usage is %d lines; keep it terse", lines)
		}
	}
	// Per-command usage, through `help <cmd>` and through `<cmd> -h`.
	for _, c := range commands() {
		for _, args := range [][]string{{"help", c.name}, {c.name, "-h"}, {c.name, "--help"}} {
			code, out, errOut := runMain(t, nil, args...)
			if code != ExitOK || errOut != "" || !strings.HasPrefix(out, "Usage: ghmirror "+c.name) || !strings.Contains(out, c.summary) {
				t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errOut)
			}
		}
	}
	for _, args := range [][]string{{"version"}, {"--version"}, {"-version"}} {
		code, out, errOut := runMain(t, nil, args...)
		if code != ExitOK || out != "ghmirror "+version.String()+"\n" || errOut != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
}

// Every way to get the command line wrong exits 2 with one line on stderr,
// before anything is opened: none of these has a data directory.
func TestUsageErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"unknown command", []string{"sync"}, `unknown command "sync"`},
		{"unknown flag", []string{"--verbose"}, `unknown flag "--verbose"`},
		{"empty command", []string{""}, `unknown command ""`},
		{"help unknown", []string{"help", "sync"}, `help: unknown command "sync"`},
		{"help too many", []string{"help", "serve", "check"}, "help: unknown command"},
		{"version arg", []string{"version", "now"}, `version: unexpected argument "now"`},
		{"version flag", []string{"version", "--short"}, "version: flag provided but not defined"},
		{"serve arg", []string{"serve", "now"}, `serve: unexpected argument "now"`},
		{"serve flag", []string{"serve", "--port", "1"}, "serve: flag provided but not defined"},
		{"check arg", []string{"check", "all"}, `check: unexpected argument "all"`},
		{"refs-at none", []string{"refs-at"}, "refs-at: want exactly <repo> and <RFC3339>, got 0"},
		{"refs-at one", []string{"refs-at", "a/b"}, "got 1 argument"},
		{"refs-at three", []string{"refs-at", "a/b", "2026-01-01T00:00:00Z", "x"}, "got 3 argument"},
		{"refs-at time", []string{"refs-at", "a/b", "yesterday"}, `time "yesterday" is not an RFC 3339 time`},
		{"refs-at date only", []string{"refs-at", "a/b", "2026-01-01"}, "is not an RFC 3339 time"},
		{"refs-at flag", []string{"refs-at", "--at", "2026-01-01T00:00:00Z", "a/b"}, "refs-at: flag provided but not defined"},
		{"export none", []string{"export"}, "export: want exactly one <repo>, got 0"},
		{"export two", []string{"export", "a/b", "c/d", "--at", "2026-01-01T00:00:00Z"}, "got 2 argument"},
		{"export no at", []string{"export", "a/b"}, "export: --at <RFC3339> is required"},
		{"export at without value", []string{"export", "a/b", "--at"}, "flag needs an argument"},
		{"export bad at", []string{"export", "a/b", "--at", "noon"}, `--at "noon" is not an RFC 3339 time`},
		{"export unknown flag", []string{"export", "a/b", "--out", "x"}, "export: flag provided but not defined"},
		{"manifest arg", []string{"app-manifest", "acme"}, `app-manifest: unexpected argument "acme"`},
		{"manifest org", []string{"app-manifest", "--org", "a/b"}, "--org"},
		{"manifest org dash", []string{"app-manifest", "--org", "-acme"}, "--org"},
		{"manifest name", []string{"app-manifest", "--name", ""}, "--name must be 1 to 34 characters"},
		{"manifest name long", []string{"app-manifest", "--name", strings.Repeat("n", 35)}, "--name"},
		{"manifest github url", []string{"app-manifest", "--github-url", "ftp://github.com"}, "--github-url: must be an http or https URL"},
		{"manifest api url", []string{"app-manifest", "--github-api-url", "https://u:p@api"}, "--github-api-url"},
		{"manifest listen public", []string{"app-manifest", "--listen", "0.0.0.0:0"}, "--listen"},
		{"manifest listen any", []string{"app-manifest", "--listen", ":8080"}, "not a loopback address"},
		{"manifest listen garbage", []string{"app-manifest", "--listen", "localhost"}, "is not host:port"},
		{"manifest listen opt-in only", []string{"app-manifest", "--listen", "0.0.0.0:8080", "--allow-non-loopback"}, "--callback-url must say"},
		{"manifest callback only", []string{"app-manifest", "--listen", "0.0.0.0:8080", "--callback-url", "http://127.0.0.1:8080"}, "add --allow-non-loopback"},
		{"manifest callback host", []string{"app-manifest", "--listen", "0.0.0.0:8080", "--allow-non-loopback", "--callback-url", "http://192.0.2.1:8080"},
			`--callback-url: "http://192.0.2.1:8080" is not http://127.0.0.1:<port>`},
		{"manifest unknown flag", []string{"app-manifest", "--private"}, "app-manifest: flag provided but not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out, errOut := runMain(t, nil, tt.args...)
			if code != ExitUsage {
				t.Errorf("exit code = %d, want %d", code, ExitUsage)
			}
			if out != "" {
				t.Errorf("stdout = %q, want nothing", out)
			}
			oneLine(t, errOut)
			if !strings.Contains(errOut, tt.want) {
				t.Errorf("stderr %q does not mention %q", errOut, tt.want)
			}
		})
	}
}

func TestErrorLineIsOneLine(t *testing.T) {
	var errb bytes.Buffer
	a := newApp(nil, nil, &bytes.Buffer{}, &errb, nil)
	a.errorLine("first\nsecond\r\nthird")
	if got := errb.String(); got != "ghmirror: first; second; third\n" {
		t.Fatalf("errorLine = %q", got)
	}
	if got := printable(strings.Repeat("x", 200) + "\xff"); len(got) != 83 {
		t.Fatalf("printable did not truncate: %d bytes", len(got))
	}
	if got := printable("a\xffb"); got != "a?b" {
		t.Fatalf("printable(invalid UTF-8) = %q", got)
	}
	// No arguments at all (not even a program name) means serve; with no
	// configuration that is a failure, not a crash.
	if code := newApp(nil, nil, &bytes.Buffer{}, &errb, nil).Run(context.Background()); code != ExitFailure {
		t.Fatalf("Run without arguments = %d", code)
	}
}

func TestParseInterleaved(t *testing.T) {
	tests := []struct {
		args []string
		pos  []string
		at   string
	}{
		{nil, nil, ""},
		{[]string{"a/b", "--at", "T"}, []string{"a/b"}, "T"},
		{[]string{"--at", "T", "a/b"}, []string{"a/b"}, "T"},
		{[]string{"--at=T", "a/b", "c"}, []string{"a/b", "c"}, "T"},
		{[]string{"a", "b", "-at", "T", "c"}, []string{"a", "b", "c"}, "T"},
		{[]string{"a", "--", "--at", "T"}, []string{"a", "--at", "T"}, ""},
		{[]string{"--", "-x"}, []string{"-x"}, ""},
	}
	for _, tt := range tests {
		fs := flag.NewFlagSet("export", flag.ContinueOnError)
		at := fs.String("at", "", "")
		pos, err := parse(fs, tt.args)
		if err != nil || strings.Join(pos, "|") != strings.Join(tt.pos, "|") || *at != tt.at {
			t.Errorf("parse(%q) = %q, at %q, %v; want %q, at %q", tt.args, pos, *at, err, tt.pos, tt.at)
		}
	}
}
