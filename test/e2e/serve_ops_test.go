//go:build e2e && unix

// Package e2e holds black-box tests of the built ghmirror binary.
package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// deadline bounds every wait on the child process. These tests poll a real
// process, so they wait on conditions with a deadline; nothing sleeps for
// correctness.
const deadline = 60 * time.Second

var (
	buildOnce sync.Once
	binary    string
	errBuild  error
)

// build compiles cmd/ghmirror once per test binary.
func build(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ghmirror-e2e-*")
		if err != nil {
			errBuild = err
			return
		}
		binary = filepath.Join(dir, "ghmirror")
		cmd := exec.Command("go", "build", "-o", binary, "../../cmd/ghmirror")
		if out, err := cmd.CombinedOutput(); err != nil {
			errBuild = errors.New("go build: " + err.Error() + "\n" + string(out))
		}
	})
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	return binary
}

func TestMain(m *testing.M) {
	code := m.Run()
	if binary != "" {
		_ = os.RemoveAll(filepath.Dir(binary))
	}
	os.Exit(code)
}

// logs collects the child's stderr and lets the test wait for a record.
type logs struct {
	mu      sync.Mutex
	lines   []string
	changed chan struct{}
	// ended is closed when the child has closed stderr: it has exited, and
	// no further record will come.
	ended chan struct{}
}

func (l *logs) collect(r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		l.mu.Lock()
		l.lines = append(l.lines, scanner.Text())
		l.mu.Unlock()
		select {
		case l.changed <- struct{}{}:
		default:
		}
	}
	close(l.ended)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// record returns the first JSON log record with the given message.
func (l *logs) record(msg string) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["msg"] == msg {
			return rec
		}
	}
	return nil
}

func (l *logs) waitFor(t *testing.T, msg string) map[string]any {
	t.Helper()
	timeout := time.After(deadline)
	for {
		if rec := l.record(msg); rec != nil {
			return rec
		}
		select {
		case <-l.changed:
		case <-l.ended:
			// Every line is in by now. A child that died is reported at
			// once, with what it said, not after the deadline.
			if rec := l.record(msg); rec != nil {
				return rec
			}
			t.Fatalf("the process exited without the log record %q:\n%s", msg, l.String())
		case <-timeout:
			t.Fatalf("no log record %q within %s:\n%s", msg, deadline, l.String())
		}
	}
}

// served is one `ghmirror serve` child process.
type served struct {
	cmd    *exec.Cmd
	logs   *logs
	stdout *bytes.Buffer
	// exited receives the result of Wait.
	exited chan error
	// addr is the bound address of the ops port, public that of the
	// public one.
	addr   string
	public string
}

// serve starts the real binary on a data directory with ephemeral ports and
// waits until every service has started. GitHub is a fake API without
// installations unless extra says otherwise (later variables win); the OIDC
// settings are dummies. Nothing outside this machine is contacted.
func serve(t *testing.T, data string, extra ...string) *served {
	t.Helper()
	gh := fakegithub.New(t, clock.System{})
	secret := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(secret, []byte("unused"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &served{cmd: exec.Command(build(t)), stdout: &bytes.Buffer{}, exited: make(chan error, 1)} // no subcommand: serve
	p.cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"GHM_APP_ID=" + strconv.Itoa(fakegithub.AppID),
		"GHM_APP_KEY_FILE=" + gh.KeyFile(false),
		"GHM_GITHUB_API_URL=" + gh.URL,
		"GHM_PUBLIC_URL=https://mirror.example.com",
		"GHM_OIDC_ISSUER=https://id.example.com",
		"GHM_OIDC_CLIENT_ID=ghmirror",
		"GHM_OIDC_CLIENT_SECRET_FILE=" + secret,
		"GHM_DATA_DIR=" + data,
		"GHM_HTTP_ADDR=127.0.0.1:0",
		"GHM_OPS_ADDR=127.0.0.1:0",
	}, extra...)
	p.cmd.Stdout = p.stdout
	stderr, err := p.cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p.logs = &logs{changed: make(chan struct{}, 1), ended: make(chan struct{})}
	go func() {
		p.logs.collect(stderr) // until the child closes stderr by exiting
		p.exited <- p.cmd.Wait()
	}()
	t.Cleanup(func() { _ = p.cmd.Process.Kill() })

	p.addr, _ = p.logs.waitFor(t, "ops server listening")["addr"].(string)
	if p.addr == "" {
		t.Fatalf("the listening record has no addr:\n%s", p.logs.String())
	}
	p.logs.waitFor(t, "all services started")
	if rec := p.logs.record("http server listening"); rec != nil {
		p.public, _ = rec["addr"].(string)
	}
	return p
}

// The real binary: `serve` comes up on an empty data directory, answers on
// the ops port, and exits 0 on SIGTERM.
func TestServeOpsEndpointsAndCleanShutdown(t *testing.T) {
	data := t.TempDir()
	p := serve(t, data)
	cmd, l, exited, stdout := p.cmd, p.logs, p.exited, p.stdout
	base := "http://" + p.addr

	// The listener is bound before the record is logged, so the first
	// request already succeeds; the deadline only guards against a hang.
	client := &http.Client{Timeout: deadline}
	fetch := func(path string) (int, string) {
		t.Helper()
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v\n%s", path, err, l.String())
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if code, body := fetch("/healthz"); code != 200 || body != "ok\n" {
		t.Errorf("/healthz = %d %q", code, body)
	}
	code, body := fetch("/readyz")
	var ready struct {
		Status string `json:"status"`
		Checks []struct {
			Name string `json:"name"`
			OK   bool   `json:"ok"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(body), &ready); err != nil || code != 200 || ready.Status != "ready" || len(ready.Checks) == 0 {
		t.Errorf("/readyz = %d %q (%v)", code, body, err)
	}
	for _, c := range ready.Checks {
		if !c.OK {
			t.Errorf("readiness check %s fails", c.Name)
		}
	}
	if code, body = fetch("/metrics"); code != 200 || !strings.Contains(body, "process_start_time_seconds") || !strings.Contains(body, "ghmirror_git_command_duration_seconds") {
		t.Errorf("/metrics = %d, %d bytes", code, len(body))
	}
	if code, _ = fetch("/debug/pprof/"); code != 404 {
		t.Errorf("/debug/pprof/ = %d, want 404", code)
	}
	// The data directory was laid out and the state DB created.
	for _, p := range []string{".ghmirror/state.db", ".ghmirror/lock", "repos"} {
		if _, err := os.Stat(filepath.Join(data, p)); err != nil {
			t.Errorf("data directory: %v", err)
		}
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("serve after SIGTERM: %v\n%s", err, l.String())
		}
	case <-time.After(deadline):
		t.Fatalf("serve did not exit within %s of SIGTERM:\n%s", deadline, l.String())
	}
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("exit code = %d\n%s", code, l.String())
	}
	if l.record("shutdown requested") == nil || l.record("ghmirror stopped") == nil {
		t.Errorf("the shutdown is not logged:\n%s", l.String())
	}
	// stderr is JSON only, stdout is silent.
	for line := range strings.SplitSeq(l.String(), "\n") {
		if !json.Valid([]byte(line)) {
			t.Errorf("stderr line is not JSON: %q", line)
		}
	}
	if stdout.Len() != 0 {
		t.Errorf("serve wrote to stdout: %q", stdout.String())
	}
}

// Exit codes and streams of the real binary for the cheap commands.
func TestBinaryExitCodes(t *testing.T) {
	bin := build(t)
	for _, tt := range []struct {
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{[]string{"version"}, 0, "ghmirror ", ""},
		{[]string{"help"}, 0, "Usage: ghmirror [command]", ""},
		{[]string{"frobnicate"}, 2, "", `ghmirror: unknown command "frobnicate"`},
		{[]string{"export", "a/b"}, 2, "", "ghmirror: export: --at <RFC3339> is required"},
		{[]string{"refs-at", "a/b", "2026-01-01T00:00:00Z"}, 1, "", "is not a ghmirror data directory"},
	} {
		cmd := exec.Command(bin, tt.args...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GHM_DATA_DIR=" + t.TempDir()}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		if got := cmd.ProcessState.ExitCode(); got != tt.code {
			t.Errorf("%v: exit code %d, want %d", tt.args, got, tt.code)
		}
		if !strings.Contains(stdout.String(), tt.stdout) || (tt.stdout == "" && stdout.Len() != 0) {
			t.Errorf("%v: stdout %q", tt.args, stdout.String())
		}
		if !strings.Contains(stderr.String(), tt.stderr) || (tt.stderr == "" && stderr.Len() != 0) {
			t.Errorf("%v: stderr %q", tt.args, stderr.String())
		}
	}
}
