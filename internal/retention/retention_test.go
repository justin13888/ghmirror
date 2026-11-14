//go:build unix

package retention

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

func TestGuard(t *testing.T) {
	var free, total uint64 = 500, 1000
	var probeErr error
	m := obs.NewMetrics()
	g := NewGuard(GuardOptions{
		Path: "/data", MinFree: config.MinFree{Percent: 10}, Metrics: m,
		Probe: func(path string) (uint64, uint64, error) {
			if path != "/data" {
				t.Errorf("probed %q", path)
			}
			return free, total, probeErr
		},
	})
	paused := func() float64 { return testutil.ToFloat64(m.Paused.WithLabelValues(PauseReason)) }
	if g.Tripped() || paused() != 0 {
		t.Fatal("a new guard is tripped")
	}
	for _, step := range []struct {
		free uint64
		want bool
	}{{500, false}, {100, false}, {99, true}, {0, true}, {99, true}, {100, false}, {1000, false}, {5, true}} {
		free = step.free
		if got := g.Check(); got != step.want || g.Tripped() != step.want {
			t.Fatalf("free=%d: Check = %v, want %v", step.free, got, step.want)
		}
		if f, tot := g.Usage(); f != step.free || tot != 1000 || testutil.ToFloat64(m.DiskFree) != float64(step.free) {
			t.Fatalf("free=%d: Usage = %d/%d", step.free, f, tot)
		}
		if want := map[bool]float64{true: 1, false: 0}[step.want]; paused() != want || testutil.ToFloat64(m.DiskTotal) != 1000 {
			t.Fatalf("free=%d: paused gauge = %v", step.free, paused())
		}
	}
	// A failed measurement changes nothing, in either state.
	probeErr, free = errors.New("statfs: input/output error"), 900
	if !g.Check() || !g.Tripped() {
		t.Fatal("a failed probe cleared the guard")
	}
	probeErr = nil
	if g.Check() {
		t.Fatal("the guard did not clear")
	}
	probeErr, free = errors.New("statfs: input/output error"), 1
	if g.Check() {
		t.Fatal("a failed probe tripped the guard")
	}

	// An absolute threshold, and a disabled guard.
	abs := NewGuard(GuardOptions{MinFree: config.MinFree{Bytes: 200}, Probe: func(string) (uint64, uint64, error) { return 199, 1 << 40, nil }})
	off := NewGuard(GuardOptions{Probe: func(string) (uint64, uint64, error) { return 0, 1000, nil }})
	if !abs.Check() || off.Check() {
		t.Fatalf("absolute threshold tripped=%v, disabled guard tripped=%v", abs.Tripped(), off.Tripped())
	}

	// The real probe, on a real directory.
	onDisk := NewGuard(GuardOptions{Path: t.TempDir(), MinFree: config.MinFree{Bytes: 1}})
	onDisk.Check()
	if f, tot := onDisk.Usage(); tot == 0 || f > tot {
		t.Fatalf("statfs of the temporary directory = %d free of %d", f, tot)
	}
	if _, _, err := Statfs(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("statfs of a missing path succeeded")
	}
}

type env struct {
	t       *testing.T
	clock   *clock.Fake
	up      *fakeupstream.Server
	git     *gitx.Runner
	state   *state.Store
	mirrors *mirror.Store
	metrics *obs.Metrics
	creds   *gitx.Credentials
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	e := &env{t: t, clock: clock.NewFake(t0), up: fakeupstream.New(t), metrics: obs.NewMetrics()}
	e.creds = &gitx.Credentials{Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword}
	layout, err := datadir.Prepare(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lock, err := layout.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if e.state, err = state.Open(context.Background(), layout.StateDB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.state.Close()
		_ = lock.Release()
	})
	if e.git, err = gitx.New(gitx.Options{
		Home: layout.Home, TmpDir: layout.Tmp, Metrics: e.metrics, ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"},
	}); err != nil {
		t.Fatal(err)
	}
	if e.mirrors, err = mirror.NewStore(mirror.Options{Root: layout.Repos, Git: e.git, Lock: lock, Clock: e.clock, Metrics: e.metrics}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) pass(retention time.Duration) *Pass {
	e.t.Helper()
	p, err := New(Options{State: e.state, Mirrors: e.mirrors, Retention: retention, Clock: e.clock, Metrics: e.metrics})
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

// repo mirrors a new upstream repository with one archived tip, and gives
// it a state row in the status.
func (e *env) repo(id int64, status state.Status) *mirror.Repo {
	e.t.Helper()
	ctx := context.Background()
	name := "acme/r" + strings.Repeat("x", int(id))
	u := e.up.Create(name)
	u.Commit("main", "base")
	u.Commit("topic", "old")
	m, err := e.mirrors.Init(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := m.Sync(ctx, u.URL(), e.creds); err != nil {
		e.t.Fatal(err)
	}
	u.ForcePush("topic", "new")
	if _, err := m.Sync(ctx, u.URL(), e.creds); err != nil {
		e.t.Fatal(err)
	}
	e.row(id, name, status)
	return m
}

func (e *env) row(id int64, name string, status state.Status) {
	e.t.Helper()
	ctx := context.Background()
	if _, _, err := e.state.UpsertRepo(ctx, state.Discovered{ID: id, InstallationID: 1, FullName: name}, state.StatusPending, e.clock.Now()); err != nil {
		e.t.Fatal(err)
	}
	if err := e.state.SetStatus(ctx, id, status, e.clock.Now()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) status(id int64) state.Status {
	e.t.Helper()
	r, err := e.state.GetRepo(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Status
}

func (e *env) archives(m *mirror.Repo) int {
	e.t.Helper()
	a, err := m.Archives(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return len(a)
}

func TestNewValidates(t *testing.T) {
	e := newEnv(t)
	for name, o := range map[string]Options{
		"no state":           {Mirrors: e.mirrors},
		"no mirrors":         {State: e.state},
		"negative retention": {State: e.state, Mirrors: e.mirrors, Retention: -1},
		"negative interval":  {State: e.state, Mirrors: e.mirrors, Interval: -1},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	p, err := New(Options{State: e.state, Mirrors: e.mirrors})
	if err != nil || !p.Forever() || p.interval != DefaultInterval {
		t.Fatalf("defaults: %+v, %v", p, err)
	}
}

func TestPassIsDueDaily(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := e.pass(30 * day)
	due := func() bool {
		t.Helper()
		d, err := p.Due(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if last, err := p.LastPass(ctx); err != nil || !last.IsZero() || !due() {
		t.Fatalf("before the first pass: last=%v due=%v err=%v", last, due(), err)
	}
	if _, err := p.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if last, _ := p.LastPass(ctx); !last.Equal(t0) || due() {
		t.Fatalf("right after a pass: last=%v due=%v", last, due())
	}
	e.clock.Advance(day - time.Second)
	if due() {
		t.Fatal("due before a day has passed")
	}
	e.clock.Advance(time.Second)
	if !due() {
		t.Fatal("not due after a day")
	}
	// The clock stepped back past the last pass, or the stored time is
	// unreadable: run rather than wait for a time that may never come.
	e.clock.Set(t0.Add(-time.Hour))
	if !due() {
		t.Fatal("not due after the clock went backwards")
	}
	if err := e.state.SetMeta(ctx, MetaLastRun, "yesterday"); err != nil {
		t.Fatal(err)
	}
	if !due() {
		t.Fatal("not due with an unreadable last-pass time")
	}
	if got := testutil.ToFloat64(e.metrics.RetentionPasses.WithLabelValues("ok")); got != 1 {
		t.Errorf("passes counted = %v", got)
	}
}

func TestPassExpiresAndRemoves(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	live := e.repo(1, state.StatusOK)
	orphan := e.repo(2, state.StatusOrphaned)
	skipped := e.repo(3, state.StatusSkipped)
	e.row(4, "acme/never-cloned", state.StatusSkipped)
	e.row(5, "acme/lost", state.StatusOrphaned) // orphaned, directory already gone
	e.repo(6, state.StatusFailing)              // failing syncs do not exempt it from retention

	// Forever: nothing is expired or removed, however old.
	e.clock.Advance(10 * 365 * day)
	res, err := e.pass(0).Run(ctx)
	if err != nil || res != (Result{}) || e.archives(live) != 1 || e.status(2) != state.StatusOrphaned {
		t.Fatalf("forever pass = %+v, %v", res, err)
	}
	e.clock.Set(t0)

	p := e.pass(30 * day)
	// Inside the window: nothing happens.
	e.clock.Advance(29 * day)
	if res, err := p.Run(ctx); err != nil || res.PrunedRefs != 0 || res.RemovedRepos != 0 || res.Repos != 4 {
		t.Fatalf("pass inside the window = %+v, %v", res, err)
	}
	// Past it.
	e.clock.Advance(2 * day)
	res, err = p.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Repositories 2 and 3 are removed first; 1 and 6 lose their archive.
	if res.RemovedRepos != 2 || res.Repos != 2 || res.PrunedRefs != 2 || res.Failed != 0 {
		t.Fatalf("pass past the window = %+v", res)
	}
	if e.archives(live) != 0 {
		t.Fatal("the live repository kept its expired archive ref")
	}
	for id, want := range map[int64]state.Status{
		1: state.StatusOK, 2: state.StatusExpired, 3: state.StatusExpired,
		4: state.StatusSkipped, // filtered and never cloned: nothing to expire
		5: state.StatusExpired, // its data is gone already
		6: state.StatusFailing,
	} {
		if got := e.status(id); got != want {
			t.Errorf("repository %d is %s, want %s", id, got, want)
		}
	}
	for _, m := range []*mirror.Repo{orphan, skipped} {
		if _, err := os.Stat(m.Path()); !os.IsNotExist(err) {
			t.Errorf("%s still exists: %v", m.Path(), err)
		}
	}
	if testutil.ToFloat64(e.metrics.RemovedRepos) != 2 || testutil.ToFloat64(e.metrics.RemovedRepoBytes) <= 0 {
		t.Error("removal metrics were not recorded")
	}
	row, err := e.state.GetRepo(ctx, 1)
	if size, _ := live.Size(); err != nil || row.SizeBytes != size {
		t.Errorf("recorded size = %d, on disk %d (%v)", row.SizeBytes, size, err)
	}
	// Running it again finds nothing left to do.
	if res, err := p.Run(ctx); err != nil || res.RemovedRepos != 0 || res.PrunedRefs != 0 {
		t.Fatalf("second pass = %+v, %v", res, err)
	}
}

// One repository that cannot be processed does not stop the pass, and a
// cancelled pass is not recorded as done.
func TestPassSurvivesABrokenRepository(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	broken, fine := e.repo(1, state.StatusOK), e.repo(2, state.StatusOK)
	// The repository loses its object store: git cannot work on it.
	if err := os.RemoveAll(filepath.Join(broken.Path(), "objects")); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(31 * day)
	p := e.pass(30 * day)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Run(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled pass = %v", err)
	}
	if due, _ := p.Due(ctx); !due || e.archives(fine) != 1 {
		t.Fatal("a cancelled pass was recorded or did work")
	}

	res, err := p.Run(ctx)
	if err == nil || res.Failed != 1 || res.Repos != 2 || res.PrunedRefs != 1 || e.archives(fine) != 0 {
		t.Fatalf("pass with a broken repository = %+v, %v", res, err)
	}
	if got := testutil.ToFloat64(e.metrics.RetentionPasses.WithLabelValues("error")); got != 1 {
		t.Errorf("failed passes counted = %v", got)
	}
	// It is still recorded: the next attempt is tomorrow's, not the next
	// cycle's.
	if due, _ := p.Due(ctx); due {
		t.Fatal("a pass with a failure is due again at once")
	}

	// A read-only store refuses, and nothing is marked expired.
	e.row(3, "acme/orphan", state.StatusOrphaned)
	ro, err := mirror.NewStore(mirror.Options{Root: filepath.Dir(fine.Path()), Git: e.git})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.mirrors.Init(ctx, 3); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(31 * day)
	roPass, err := New(Options{State: e.state, Mirrors: ro, Retention: 30 * day, Clock: e.clock})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := roPass.RemoveExpired(ctx); !errors.Is(err, mirror.ErrReadOnly) || n != 0 || e.status(3) != state.StatusOrphaned {
		t.Fatalf("read-only removal = %d, %v, status %s", n, err, e.status(3))
	}
}
