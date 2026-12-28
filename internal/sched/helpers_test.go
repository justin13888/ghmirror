//go:build unix

package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// TestMain lets the test binary double as git's askpass helper.
func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const (
	poll = 2 * time.Minute
	day  = 24 * time.Hour
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// settings are what a test may change before the scheduler is built.
type settings struct {
	include, exclude        []string
	skipArchived, skipForks bool
	retention               time.Duration
	workers                 int
	pingURL                 string
	apiTimeout              time.Duration
	wait                    func(context.Context, time.Duration) error
	// lfs turns LFS on, with these caps.
	lfs *lfs.Options
	// archive are the kinds of the archive to read.
	archive []state.ArchiveKind
}

type env struct {
	t       *testing.T
	set     settings
	layout  datadir.Layout
	lock    *datadir.Lock
	clock   *clock.Fake
	up      *fakeupstream.Server
	gh      *fakegithub.Server
	git     *gitx.Runner
	metrics *obs.Metrics
	// logs holds the scheduler's own log lines; other loggers go to all.
	logs  *lockedBuffer
	all   *lockedBuffer
	spans *tracetest.InMemoryExporter
	trace *obs.Tracing
	// free is what the disk probe reports, out of 1000 bytes.
	free atomic.Uint64
	// probeFails makes the disk probe return an error.
	probeFails atomic.Bool
	// lfsFree is what the probe of the LFS volume reports, out of 1 MiB.
	lfsFree atomic.Uint64
	lfs     *lfs.Mirror
	archive *archive.Archive

	state   *state.Store
	mirrors *mirror.Store
	client  *github.Client
	guard   *retention.Guard
	pass    *retention.Pass
	s       *Scheduler
}

func newEnv(t *testing.T, change ...func(*settings)) *env {
	t.Helper()
	t.Parallel()
	e := &env{
		t: t, clock: clock.NewFake(t0), metrics: obs.NewMetrics(),
		logs: &lockedBuffer{}, all: &lockedBuffer{}, spans: tracetest.NewInMemoryExporter(),
		set: settings{include: []string{"*/*"}, retention: 365 * day, workers: 4, apiTimeout: 10 * time.Second},
	}
	for _, fn := range change {
		fn(&e.set)
	}
	e.free.Store(500)
	e.lfsFree.Store(1 << 20)
	e.up = fakeupstream.New(t)
	e.gh = fakegithub.New(t, e.clock)
	e.gh.ProtectUpstream(e.up)
	e.trace = obs.NewTracing(e.spans, "test")
	t.Cleanup(func() { _ = e.trace.Shutdown(context.Background()) })
	layout, err := datadir.Prepare(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.layout = layout
	if e.lock, err = layout.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if e.state != nil {
			_ = e.state.Close()
		}
		if e.lock.Held() {
			_ = e.lock.Release()
		}
	})
	e.git, err = gitx.New(gitx.Options{
		Home: layout.Home, TmpDir: layout.Tmp, Logger: obs.NewLogger(e.all, slog.LevelDebug), Metrics: e.metrics,
		Tracer: e.trace.Tracer(), WaitDelay: 2 * time.Second, ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.start()
	return e
}

// start builds everything a process builds at startup, over the same data
// directory: after the first call it is a restart.
func (e *env) start() {
	e.t.Helper()
	ctx := context.Background()
	var err error
	if e.state != nil {
		_ = e.state.Close()
	}
	if e.state, err = state.Open(ctx, e.lock); err != nil {
		e.t.Fatal(err)
	}
	other := obs.NewLogger(e.all, slog.LevelDebug)
	if e.mirrors, err = mirror.NewStore(mirror.Options{
		Root: e.layout.Repos, Git: e.git, Lock: e.lock, Clock: e.clock, Logger: other, Metrics: e.metrics,
	}); err != nil {
		e.t.Fatal(err)
	}
	if e.client, err = github.New(github.Options{
		AppID: fakegithub.AppID, Key: e.gh.Key(), APIURL: e.gh.URL, GitURL: e.up.URL,
		HTTP: &http.Client{Timeout: e.set.apiTimeout}, Clock: e.clock, Logger: other, Metrics: e.metrics,
		Tracer: e.trace.Tracer(),
	}); err != nil {
		e.t.Fatal(err)
	}
	e.guard = retention.NewGuard(retention.GuardOptions{
		Path: e.layout.Root, MinFree: config.MinFree{Percent: 10}, Logger: other, Metrics: e.metrics,
		Probe: func(string) (uint64, uint64, error) {
			if e.probeFails.Load() {
				return 0, 0, errors.New("statfs: input/output error")
			}
			return e.free.Load(), 1000, nil
		},
	})
	passOpts := retention.Options{
		State: e.state, Mirrors: e.mirrors, Retention: e.set.retention, Clock: e.clock, Logger: other, Metrics: e.metrics,
	}
	if e.set.lfs != nil {
		e.startLFS(other)
		passOpts.LFS = e.lfs
	}
	passOpts.Archive = e.startArchive(other)
	if e.pass, err = retention.New(passOpts); err != nil {
		e.t.Fatal(err)
	}
	filter, err := NewFilter(e.set.include, e.set.exclude, e.set.skipArchived, e.set.skipForks)
	if err != nil {
		e.t.Fatal(err)
	}
	if e.s, err = New(Options{
		State: e.state, Mirrors: e.mirrors, GitHub: e.client, Guard: e.guard, Retention: e.pass, LFS: e.lfs, Archive: e.archive, Filter: filter,
		PollInterval: poll, Workers: e.set.workers, HealthcheckPingURL: e.set.pingURL, Clock: e.clock,
		Rand: func() float64 { return 0 }, Wait: e.set.wait,
		Logger: obs.NewLogger(e.logs, slog.LevelDebug), Metrics: e.metrics, Tracer: e.trace.Tracer(),
	}); err != nil {
		e.t.Fatal(err)
	}
}

// add creates a repository upstream, with one commit on main, and grants
// the installation access to it.
func (e *env) add(installation, id int64, fullName string) *fakeupstream.Repo {
	e.t.Helper()
	u := e.up.Create(fullName)
	u.Commit("main", "initial")
	e.gh.AddRepo(installation, fakegithub.Repo{ID: id, FullName: fullName})
	return u
}

// cycle moves the clock one poll interval on and runs a cycle.
func (e *env) cycle() CycleResult {
	e.t.Helper()
	e.clock.Advance(poll)
	return e.s.Cycle(context.Background())
}

// healthy runs a cycle that must complete without a failed sync.
func (e *env) healthy() CycleResult {
	e.t.Helper()
	res := e.cycle()
	if !res.Completed || res.Failed != 0 || res.DiscoveryErr != nil {
		e.t.Fatalf("cycle = %+v, want completed without failures\n%s", res, e.logs.String())
	}
	return res
}

func (e *env) row(id int64) state.Repo {
	e.t.Helper()
	r, err := e.state.GetRepo(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) status(id int64) state.Status { return e.row(id).Status }

func (e *env) hasDir(id int64) bool {
	_, err := e.mirrors.Open(id)
	return err == nil
}

// dirs lists what is under repos/, whatever it is called.
func (e *env) dirs() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.layout.Repos)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (e *env) mirror(id int64) *mirror.Repo {
	e.t.Helper()
	m, err := e.mirrors.Open(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

// mirrored reports whether the mirror's live refs equal upstream's.
func (e *env) mirrored(id int64, u *fakeupstream.Repo) bool {
	e.t.Helper()
	m, err := e.mirrors.Open(id)
	if err != nil {
		return false
	}
	live, err := m.Live(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return maps.Equal(live.Refs, u.Refs())
}

func (e *env) assertMirrored(id int64, u *fakeupstream.Repo) {
	e.t.Helper()
	if !e.mirrored(id, u) {
		e.t.Fatalf("repository %d does not equal upstream\n%s", id, e.logs.String())
	}
}

// gitIn runs git in a mirror and reports whether it succeeded.
func (e *env) gitIn(id int64, args ...string) (string, error) {
	res, err := e.git.Run(context.Background(), gitx.Cmd{Dir: filepath.Join(e.layout.Repos, itoa(id)+".git"), Args: args})
	return strings.TrimSpace(string(res.Stdout)), err
}

// upstreamHits counts the authenticated requests git made for a repository.
func (e *env) upstreamHits(name string) int {
	n := 0
	for _, r := range e.up.Requests() {
		if strings.HasPrefix(r.Path, "/"+name+".git/") {
			n++
		}
	}
	return n
}

// records parses the scheduler's log lines.
func (e *env) records() []map[string]any {
	e.t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(e.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			e.t.Fatalf("log line is not JSON: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

// assertNoTokenAnywhere checks the logs of every component and the state
// DB's error texts for the tokens the fake API issued.
func (e *env) assertNoTokenAnywhere() {
	e.t.Helper()
	rows, err := e.state.ListRepos(context.Background(), state.ListFilter{})
	if err != nil {
		e.t.Fatal(err)
	}
	haystack := e.logs.String() + e.all.String()
	for _, r := range rows {
		haystack += r.LastError
	}
	for _, tok := range e.gh.Tokens() {
		if strings.Contains(haystack, tok) {
			e.t.Fatalf("token %q leaked into logs or state", tok)
		}
	}
}

// eventually polls until cond holds; it fails the test after a generous
// deadline.
func (e *env) eventually(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s\n%s", what, e.logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *env) hasRow(id int64) bool {
	_, err := e.state.GetRepo(context.Background(), id)
	return !errors.Is(err, state.ErrNotFound)
}

func itoa(id int64) string { return strconv.FormatInt(id, 10) }
