//go:build unix

// Package interop runs what the interoperability tests share: a real OpenID
// Connect provider in a container (podman or docker), and the real ghmirror
// binary against a fake GitHub that has nothing to mirror.
package interop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

var pinned = regexp.MustCompile(`(?m)^FROM (\S+:\S+@sha256:[a-f0-9]{64})$`)

// Image is the image of the Containerfile next to the test, pinned by tag
// and digest.
func Image(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := pinned.FindSubmatch(body)
	if m == nil {
		t.Fatal("Containerfile has no FROM line pinned by tag and digest")
	}
	return string(m[1])
}

// Engine is the container engine: CONTAINER_ENGINE, else the first of podman
// and docker that is installed.
func Engine(t *testing.T) string {
	t.Helper()
	if engine := os.Getenv("CONTAINER_ENGINE"); engine != "" {
		return engine
	}
	for _, engine := range []string{"podman", "docker"} {
		if _, err := exec.LookPath(engine); err == nil {
			return engine
		}
	}
	t.Fatal("neither podman nor docker is installed: this test needs one of them")
	return ""
}

// Start runs a container until the test ends and returns its name. args are
// what follows `run` and the options every such container has. It is root
// inside: with rootless podman that is the invoking user, who can always
// read a bind-mounted fixture.
func Start(ctx context.Context, t *testing.T, engine string, args ...string) string {
	t.Helper()
	name := fmt.Sprintf("ghmirror-interop-%d-%d", os.Getpid(), time.Now().UnixNano())
	args = append([]string{"run", "--detach", "--rm", "--name", name, "--user", "0:0"}, args...)
	out, err := exec.CommandContext(ctx, engine, args...).CombinedOutput() //nolint:gosec // G204: the test's own arguments
	if err != nil {
		t.Fatalf("%s run: %v\n%s", engine, err, out)
	}
	after := context.WithoutCancel(ctx) // the cleanup also runs past the deadline
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.CommandContext(after, engine, "logs", name).CombinedOutput() //nolint:gosec // G204: as above
			t.Logf("container logs:\n%s", logs)
		}
		_ = exec.CommandContext(after, engine, "rm", "--force", name).Run() //nolint:gosec // G204: as above
	})
	return name
}

// HostAddr is the address the engine published the container's port at.
func HostAddr(ctx context.Context, t *testing.T, engine, name, port string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, engine, "port", name, port+"/tcp").Output() //nolint:gosec // G204: the test's own arguments
	if err != nil {
		t.Fatalf("%s port %s: %v", engine, name, err)
	}
	// "127.0.0.1:43211"; docker may add a line per address family.
	addr, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if _, _, err := net.SplitHostPort(addr); err != nil {
		t.Fatalf("%s port %s answered %q: %v", engine, name, out, err)
	}
	return addr
}

// Ghmirror is the running binary.
type Ghmirror struct {
	bin string
	env []string
	// Public is the address of its public listener.
	Public string
}

// Serve builds and starts ghmirror with the public URL and these additional
// settings, and waits until it is ready.
func Serve(ctx context.Context, t *testing.T, public string, settings ...string) *Ghmirror {
	t.Helper()
	gh := fakegithub.New(t, clock.System{})
	dir := t.TempDir()
	g := &Ghmirror{bin: filepath.Join(dir, "ghmirror")}
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", g.bin, "../../../cmd/ghmirror").CombinedOutput(); err != nil { //nolint:gosec // G204: the test's own arguments
		t.Fatalf("go build: %v\n%s", err, out)
	}
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o750); err != nil {
		t.Fatal(err)
	}
	g.env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"GHM_DATA_DIR=" + data,
		"GHM_APP_ID=" + strconv.Itoa(fakegithub.AppID),
		"GHM_APP_KEY_FILE=" + gh.KeyFile(false),
		"GHM_GITHUB_API_URL=" + gh.URL,
		"GHM_PUBLIC_URL=" + public,
		"GHM_HTTP_ADDR=127.0.0.1:0",
		"GHM_OPS_ADDR=127.0.0.1:0",
	}, settings...)
	logs := &records{}
	serve := exec.CommandContext(context.WithoutCancel(ctx), g.bin, "serve") //nolint:gosec // G204: the binary built above
	serve.Env, serve.Stderr = g.env, logs
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = serve.Process.Kill()
		_ = serve.Wait()
		if t.Failed() {
			t.Logf("ghmirror logs:\n%s", logs.String())
		}
	})
	// The addresses the kernel gave it are in its own log.
	ops := logs.addr(ctx, t, "ops server listening")
	g.Public = logs.addr(ctx, t, "http server listening")
	WaitOK(ctx, t, "http://"+ops+"/readyz")
	return g
}

// Check runs `ghmirror check` with the same settings and returns its report.
func (g *Ghmirror) Check(ctx context.Context, t *testing.T) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, g.bin, "check") //nolint:gosec // G204: the binary Serve built
	cmd.Env = g.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ghmirror check: %v\n%s", err, out)
	}
	return string(out)
}

// records collects the JSON log lines ghmirror writes to stderr.
type records struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *records) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *records) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// addr waits for the log record with the message and returns its "addr":
// the address a listener was bound to.
func (r *records) addr(ctx context.Context, t *testing.T, msg string) string {
	t.Helper()
	for {
		for line := range strings.SplitSeq(r.String(), "\n") {
			var rec struct {
				Msg  string `json:"msg"`
				Addr string `json:"addr"`
			}
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Msg == msg && rec.Addr != "" {
				return rec.Addr
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no log record %q in time:\n%s", msg, r.String())
		case <-time.After(50 * time.Millisecond): // polling another process
		}
	}
}

// WaitOK polls another process's URL until it answers 200.
func WaitOK(ctx context.Context, t *testing.T, url string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	var last string
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			last = resp.Status
		} else {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not answer 200 in time: %s", url, last)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
