package mirror

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// argvRecorder is a stand-in for git that appends its arguments to a file
// and then runs the real git: what `ps` would have shown for the child.
func argvRecorder(t *testing.T, logPath string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$0\" \"$@\" >>'%s'\nexec '%s' \"$@\"\n", logPath, realGit)
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	return path
}

// procArgv returns the command lines of every process we can read.
func procArgv(t *testing.T) []byte {
	t.Helper()
	paths, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	var all []byte
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			all = append(all, b...)
			all = append(all, '\n')
		}
	}
	return all
}

func TestAcceptance_TokenNeverLeaks(t *testing.T) {
	const token = "ghs_ThisInstallationTokenMustNeverLeak0123"
	e := newEnv(t)
	e.up.SetCredentials("x-access-token", token)
	creds := &gitx.Credentials{Username: "x-access-token", Password: token}
	ctx := context.Background()

	argvLog := filepath.Join(t.TempDir(), "argv.log")
	spans := tracetest.NewInMemoryExporter()
	tracing := obs.NewTracing(spans, "test")
	git, err := gitx.New(gitx.Options{
		GitPath:  argvRecorder(t, argvLog),
		Home:     e.layout.Home,
		TmpDir:   e.layout.Tmp,
		Logger:   obs.NewLogger(e.logs, slog.LevelDebug),
		Metrics:  e.metrics,
		Tracer:   tracing.Tracer(),
		ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.git = git
	e.reopen()

	u := e.up.Create("secret")
	u.Commit("main", "one")
	u.Commit("topic", "two")
	r := e.repo(1)

	// While git is talking to upstream, look at every process's argv.
	var liveArgv []byte
	e.up.OnRequest(func(fakeupstream.Request) {
		liveArgv = append(liveArgv, procArgv(t)...)
	})
	var errs []string
	sync := func(url string, c *gitx.Credentials) {
		e.clock.Advance(time.Minute)
		if _, err := r.Sync(ctx, url, c); err != nil {
			errs = append(errs, err.Error())
		}
	}
	sync(u.URL(), creds)
	u.ForcePush("topic", "rewritten")
	u.DeleteRef("refs/heads/main")
	u.Commit("main", "again")
	sync(u.URL(), creds)
	e.up.OnRequest(nil)
	e.assertMirrors(r, u)
	if len(errs) != 0 {
		t.Fatalf("syncs failed: %v", errs)
	}

	// Failures, where git is most talkative: a repository that does not
	// exist, a token upstream no longer accepts, a dead server.
	sync(e.up.URL+"/missing.git", creds)
	e.up.SetCredentials("x-access-token", "rotated")
	sync(u.URL(), creds)
	sync("http://127.0.0.1:1/nothing.git", creds)
	if len(errs) != 3 {
		t.Fatalf("expected three failed syncs, got %d: %v", len(errs), errs)
	}
	if err := r.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Bundle(ctx, io.Discard, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tracing.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// The test is only meaningful if the token was really used.
	used := false
	for _, c := range e.up.Seen() {
		used = used || c.Password == token
	}
	if !used {
		t.Fatal("upstream never saw the token")
	}
	if len(liveArgv) == 0 || !bytes.Contains(liveArgv, []byte("remote-http")) {
		t.Fatal("no git process was observed while it talked to upstream")
	}

	needle := []byte(token)
	check := func(where string, data []byte) {
		t.Helper()
		if bytes.Contains(data, needle) {
			t.Errorf("the token appears in %s", where)
		}
	}
	check("argv of a running process", liveArgv)
	argv, err := os.ReadFile(argvLog)
	if err != nil || !bytes.Contains(argv, []byte("ls-remote")) {
		t.Fatalf("argv log is unusable: %v", err)
	}
	check("the argv ghmirror passed to git", argv)
	check("a log line", []byte(e.logs.String()))
	check("an error string", []byte(strings.Join(errs, "\n")))
	var spanText strings.Builder
	for _, s := range spans.GetSpans() {
		fmt.Fprintln(&spanText, s.Name, s.Attributes, s.Status.Description, s.Events)
	}
	if !strings.Contains(spanText.String(), "git fetch") {
		t.Fatalf("no git spans were recorded:\n%s", spanText.String())
	}
	check("a span", []byte(spanText.String()))

	// Every file under the data directory: repository, HOME and TMPDIR.
	files := 0
	err = filepath.WalkDir(e.data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		check("the file "+path, data)
		check("a file name", []byte(path))
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("walk data directory: %d files, %v", files, err)
	}
	if _, err := os.Stat(filepath.Join(r.Path(), "FETCH_HEAD")); !os.IsNotExist(err) {
		t.Errorf("FETCH_HEAD exists: %v", err)
	}
	if cfg := e.mustRun(r, "config", "list", "--local"); strings.Contains(cfg, "url") || strings.Contains(cfg, "remote.") {
		t.Errorf("the repository config mentions a remote:\n%s", cfg)
	}
}
