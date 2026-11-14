package mirror

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// TestMain lets the test binary double as the askpass helper: git re-executes
// it with the marker variable set, exactly as it does the ghmirror binary.
func TestMain(m *testing.M) {
	gitx.AskpassMain()
	if runRole() {
		return
	}
	os.Exit(m.Run())
}

var errCrash = errors.New("simulated crash")

// t0 is where every test's fake clock starts.
var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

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

type env struct {
	t       *testing.T
	data    string
	layout  datadir.Layout
	lock    *datadir.Lock
	up      *fakeupstream.Server
	git     *gitx.Runner
	store   *Store
	clock   *clock.Fake
	logs    *lockedBuffer
	metrics *obs.Metrics
	creds   *gitx.Credentials
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	e := &env{
		t:       t,
		data:    t.TempDir(),
		up:      fakeupstream.New(t),
		clock:   clock.NewFake(t0),
		logs:    &lockedBuffer{},
		metrics: obs.NewMetrics(),
		creds:   &gitx.Credentials{Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword},
	}
	layout, err := datadir.Prepare(e.data)
	if err != nil {
		t.Fatal(err)
	}
	e.layout = layout
	if e.lock, err = layout.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if e.lock != nil && e.lock.Held() {
			_ = e.lock.Release()
		}
	})
	e.git = e.runner("")
	e.reopen()
	return e
}

// runner builds a gitx.Runner over the env's directories; gitPath overrides
// the git executable (for the argv-recording wrapper).
func (e *env) runner(gitPath string) *gitx.Runner {
	e.t.Helper()
	git, err := gitx.New(gitx.Options{
		GitPath:   gitPath,
		Home:      e.layout.Home,
		TmpDir:    e.layout.Tmp,
		Logger:    obs.NewLogger(e.logs, slog.LevelDebug),
		Metrics:   e.metrics,
		WaitDelay: 2 * time.Second,
		// The askpass helper is this (race-instrumented) test binary; the
		// race runtime otherwise sleeps a second at every exit.
		ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return git
}

// reopen replaces the store, as a process restart would: caches, mutexes
// and test hooks are gone.
func (e *env) reopen() {
	e.t.Helper()
	store, err := NewStore(Options{
		Root:    e.layout.Repos,
		Git:     e.git,
		Lock:    e.lock,
		Clock:   e.clock,
		Logger:  obs.NewLogger(e.logs, slog.LevelDebug),
		Metrics: e.metrics,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.store = store
}

func (e *env) repo(id int64) *Repo {
	e.t.Helper()
	r, err := e.store.Init(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// sync advances the clock and syncs, failing the test on error.
func (e *env) sync(r *Repo, u *fakeupstream.Repo) SyncResult {
	e.t.Helper()
	e.clock.Advance(10 * time.Second)
	res, err := r.Sync(context.Background(), u.URL(), e.creds)
	if err != nil {
		e.t.Fatalf("sync: %v", err)
	}
	return res
}

// crashAt syncs with a hook that aborts at the given step.
func (e *env) crashAt(r *Repo, u *fakeupstream.Repo, step Step) {
	e.t.Helper()
	e.clock.Advance(10 * time.Second)
	reached := false
	r.hook = func(s Step) error {
		if s == step {
			reached = true
			return errCrash
		}
		return nil
	}
	_, err := r.Sync(context.Background(), u.URL(), e.creds)
	r.hook = nil
	if !errors.Is(err, errCrash) || !reached {
		e.t.Fatalf("sync did not crash at %s: err=%v", step, err)
	}
}

// run executes git in the mirror and returns trimmed stdout.
func (e *env) run(r *Repo, args ...string) (string, error) {
	out, err := r.git(context.Background(), args...)
	return strings.TrimSpace(string(out)), err
}

func (e *env) mustRun(r *Repo, args ...string) string {
	e.t.Helper()
	out, err := e.run(r, args...)
	if err != nil {
		e.t.Fatalf("git %s: %v", args[0], err)
	}
	return out
}

func (e *env) exists(r *Repo, oid string) bool {
	_, err := e.run(r, "cat-file", "-e", oid+"^{object}")
	return err == nil
}

func (e *env) fsck(r *Repo) {
	e.t.Helper()
	if out, err := e.run(r, "fsck", "--connectivity-only", "--no-dangling"); err != nil {
		e.t.Fatalf("fsck: %v\n%s", err, out)
	}
}

func (e *env) live(r *Repo) RefMap {
	e.t.Helper()
	m, err := r.Live(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

func (e *env) archives(r *Repo) []ArchiveRef {
	e.t.Helper()
	a, err := r.Archives(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

// archiveOf returns the archive ref holding (name, oid), failing if there is
// not exactly one.
func (e *env) archiveOf(r *Repo, name, oid string) ArchiveRef {
	e.t.Helper()
	var found []ArchiveRef
	for _, a := range e.archives(r) {
		if a.Name == name && a.OID == oid {
			found = append(found, a)
		}
	}
	if len(found) != 1 {
		e.t.Fatalf("archive refs for %s@%s: got %d, want 1 (%v)", name, oid, len(found), found)
	}
	return found[0]
}

// assertMirrors checks that the live refs and HEAD equal upstream's and that
// the snapshot log's tip records exactly that.
func (e *env) assertMirrors(r *Repo, u *fakeupstream.Repo) {
	e.t.Helper()
	live := e.live(r)
	want := u.Refs()
	if !maps.Equal(live.Refs, want) {
		e.t.Fatalf("live refs differ from upstream:\n got %v\nwant %v", live.Refs, want)
	}
	if len(want) > 0 {
		if head := u.Git("symbolic-ref", "HEAD"); live.Head != head {
			if _, ok := want[head]; ok {
				e.t.Fatalf("HEAD = %q, want %q", live.Head, head)
			}
		}
	}
	e.assertLogCurrent(r)
}

// assertLogCurrent checks that the newest snapshot equals the live map.
func (e *env) assertLogCurrent(r *Repo) {
	e.t.Helper()
	live := e.live(r)
	at, _, err := r.RefsAt(context.Background(), time.Unix(1<<40, 0))
	if errors.Is(err, ErrBeforeFirstSnapshot) && live.Empty() {
		return
	}
	if err != nil {
		e.t.Fatalf("RefsAt(now): %v", err)
	}
	if !at.Equal(live) {
		e.t.Fatalf("log tip differs from live map:\n log %v\nlive %v", at, live)
	}
}

// clientFetch fetches one refspec from the mirror into a scratch repository
// the way a clone client would: through upload-pack with the mirror's config.
func (e *env) clientFetch(r *Repo, refspec string) error {
	e.t.Helper()
	client := filepath.Join(e.t.TempDir(), "client.git")
	ctx := context.Background()
	if _, err := e.git.Run(ctx, gitx.Cmd{Args: []string{"init", "--quiet", "--bare", client}}); err != nil {
		e.t.Fatal(err)
	}
	_, err := e.git.Run(ctx, gitx.Cmd{Dir: client, Args: []string{"fetch", "--quiet", "--no-tags", r.Path(), refspec}})
	if err != nil {
		return err
	}
	if _, err := e.git.Run(ctx, gitx.Cmd{Dir: client, Args: []string{"fsck", "--connectivity-only"}}); err != nil {
		e.t.Fatalf("client fsck after fetch: %v", err)
	}
	return nil
}
