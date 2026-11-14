package githttp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

// TestMain lets the test binary double as the askpass helper the sync
// engine hands upstream credentials through.
func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

type env struct {
	*fixture.Env
	t   *testing.T
	up  *fakeupstream.Repo
	h   *Handler
	srv *httptest.Server
}

// newEnv mirrors one repository, "Acme/Widget" with ID 1, holding two
// commits on main, a branch and a tag, and serves it without authentication.
func newEnv(t *testing.T, opts Options) *env {
	t.Helper()
	t.Parallel()
	e := &env{Env: fixture.New(t), t: t}
	e.up = e.Add(1, "Acme/Widget")
	first := e.up.Commit("main", "first")
	e.up.Commit("main", "second")
	e.up.Commit("feature/x", "side")
	e.up.Tag("v1", first)
	e.Sync(1, e.up)

	opts.State, opts.Mirror = e.State, e.Mirror
	if opts.Git == nil {
		opts.Git = e.Git
	}
	opts.Metrics = e.Metrics
	h, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	e.h = h
	e.srv = httptest.NewServer(h)
	t.Cleanup(func() {
		e.srv.CloseClientConnections()
		e.srv.Close()
	})
	return e
}

func (e *env) url(repo string) string { return e.srv.URL + "/" + repo }

// client runs git as a client would, in dir (a bare repository) when set.
func (e *env) client(dir string, version string, args ...string) (string, error) {
	e.t.Helper()
	res, err := e.Git.Run(context.Background(), gitx.Cmd{
		Dir: dir, Args: args, Config: []string{"protocol.version=" + version},
	})
	return strings.TrimSpace(string(res.Stdout)), err
}

func (e *env) mustClient(dir string, version string, args ...string) string {
	e.t.Helper()
	out, err := e.client(dir, version, args...)
	if err != nil {
		e.t.Fatalf("git %s: %v", args[0], err)
	}
	return out
}

// clone makes a bare clone and returns its directory.
func (e *env) clone(version, url string, extra ...string) string {
	e.t.Helper()
	dir := filepath.Join(e.t.TempDir(), "clone.git")
	args := append([]string{"clone", "--quiet", "--bare"}, extra...)
	e.mustClient("", version, append(args, url, dir)...)
	return dir
}

// refs lists a clone's branches and tags as "sha name" lines.
func (e *env) refs(dir string) string {
	e.t.Helper()
	return e.mustClient(dir, "2", "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
}

func (e *env) upstreamRefs() string {
	return e.up.Git("for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
}

// fakeGit returns a runner whose "git" prints a line and then blocks until
// release is called once per child, standing in for an upload-pack that is
// still working.
func fakeGit(t *testing.T) (git *gitx.Runner, release func()) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "git")
	gate := filepath.Join(dir, "gate")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho started\nexec cat \"$HOME/gate\" >/dev/null\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	git, err := gitx.New(gitx.Options{GitPath: script, Home: dir, TmpDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	// Opening a FIFO for writing blocks until the child has it open for
	// reading; closing it ends the child's cat.
	return git, func() {
		f, err := os.OpenFile(gate, os.O_WRONLY, 0)
		if err != nil {
			t.Errorf("release fake git: %v", err)
			return
		}
		_ = f.Close()
	}
}

func post(ctx context.Context, t *testing.T, url string, body io.Reader, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentTypeRequest)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
