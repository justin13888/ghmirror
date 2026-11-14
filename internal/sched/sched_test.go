//go:build unix

package sched

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

func TestNewValidates(t *testing.T) {
	e := newEnv(t)
	good := Options{
		State: e.state, Mirrors: e.mirrors, GitHub: e.client, Guard: e.guard, Retention: e.pass,
		PollInterval: poll, Workers: 1,
	}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Options){
		"no state":   func(o *Options) { o.State = nil },
		"no mirrors": func(o *Options) { o.Mirrors = nil },
		"no github":  func(o *Options) { o.GitHub = nil },
		"no guard":   func(o *Options) { o.Guard = nil },
		"no pass":    func(o *Options) { o.Retention = nil },
		"no poll":    func(o *Options) { o.PollInterval = 0 },
		"no workers": func(o *Options) { o.Workers = 0 },
	} {
		o := good
		change(&o)
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitTimer(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("waitTimer with a cancelled context: %v", err)
	}
	if err := waitTimer(context.Background(), time.Millisecond); err != nil {
		t.Errorf("waitTimer: %v", err)
	}
}

// Backoff doubles from the poll interval, is capped at an hour, and its
// jitter stays inside the upper half of the step.
func TestBackoffGrowthAndCap(t *testing.T) {
	e := newEnv(t)
	jitter := 0.0
	e.s.rand = func() float64 { return jitter }
	steps := []time.Duration{2, 4, 8, 16, 32, 60, 60, 60}
	for i, minutes := range steps {
		full := minutes * time.Minute
		jitter = 0
		if got := e.s.backoff(i + 1); got != full/2 {
			t.Errorf("backoff(%d) without jitter = %v, want %v", i+1, got, full/2)
		}
		jitter = 0.999999
		if got := e.s.backoff(i + 1); got <= full/2 || got > full || got > MaxBackoff {
			t.Errorf("backoff(%d) with full jitter = %v, want within (%v, %v]", i+1, got, full/2, full)
		}
	}
	if got := e.s.backoff(1000); got > MaxBackoff {
		t.Errorf("backoff(1000) = %v", got)
	}
}

// A repository that keeps failing backs off further each time, is never
// orphaned for it, never leaks the token into its error, and does not hold
// the others back; when upstream is repaired it recovers at once.
func TestFailingRepositoryBacksOffAlone(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	bad, good := e.add(1, 10, "acme/broken"), e.add(1, 11, "acme/fine")
	e.healthy()
	// Upstream stops serving the repository: git gets a 404.
	bad.Rename("acme/elsewhere")

	failures := 0
	var waits []time.Duration
	for range 20 {
		good.Commit("main", "keeps going")
		res := e.cycle()
		if !res.Completed || res.OK < 1 {
			t.Fatalf("cycle = %+v", res)
		}
		e.assertMirrored(11, good)
		if res.Failed == 1 {
			failures++
			row := e.row(10)
			if row.Status != state.StatusFailing || row.FailCount != failures || row.LastError == "" || row.MissingCount != 0 {
				t.Fatalf("after failure %d: %+v", failures, row)
			}
			waits = append(waits, row.NextAttemptAt.Sub(e.clock.Now()))
		}
	}
	// With the jitter fixed at zero: 1m, 2m, 4m, 8m, 16m, then the 30m cap
	// (half of the hour).
	want := []time.Duration{1, 2, 4, 8, 16, 30}
	if len(waits) != len(want) {
		t.Fatalf("failed %d times in 40 minutes, want %d: %v", len(waits), len(want), waits)
	}
	for i, w := range want {
		if waits[i] != w*time.Minute {
			t.Fatalf("waits = %v, want %v minutes", waits, want)
		}
	}
	if got := testutil.ToFloat64(e.metrics.SyncOutcomes.WithLabelValues(outcomeError)); got != float64(failures) {
		t.Errorf("error outcomes counted = %v, want %d", got, failures)
	}
	if !e.hasDir(10) || e.row(10).OrphanedAt != (time.Time{}) {
		t.Fatal("a git failure orphaned or removed the repository")
	}
	e.assertNoTokenAnywhere()

	bad.Rename("acme/broken")
	bad.Commit("main", "back")
	e.clock.Advance(MaxBackoff)
	e.healthy()
	if row := e.row(10); row.Status != state.StatusOK || row.FailCount != 0 || row.LastError != "" || !row.NextAttemptAt.IsZero() {
		t.Fatalf("after the repair = %+v", row)
	}
	e.assertMirrored(10, bad)
}

// The rate-limit pause holds back everything, git fetches included, and
// ends when GitHub said it would.
func TestRateLimitPauseIsGlobalAndEndsOnTime(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	u.Commit("main", "during the pause")
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Installations, Status: 429, Header: map[string]string{"Retry-After": "600"}})
	hits := e.up.Hits()
	limited := func() float64 { return testutil.ToFloat64(e.metrics.Paused.WithLabelValues(PauseRateLimit)) }

	res := e.cycle() // runs into the limit
	until := e.clock.Now().Add(10 * time.Minute)
	if res.Paused != PauseRateLimit || res.Dispatched != 0 || res.Completed || limited() != 1 {
		t.Fatalf("cycle that hit the limit = %+v, gauge %v", res, limited())
	}
	st, err := e.s.Status(context.Background())
	if err != nil || st.PausedReason != PauseRateLimit || !st.PausedUntil.Equal(until) {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	e.gh.ResetCalls()
	for range 4 { // 2, 4, 6 and 8 minutes in
		if res := e.cycle(); res.Paused != PauseRateLimit || res.Dispatched != 0 {
			t.Fatalf("cycle during the pause = %+v", res)
		}
	}
	if e.up.Hits() != hits || e.gh.Count("") != 0 {
		t.Fatalf("requests during the pause: %d to upstream, %d to the API", e.up.Hits()-hits, e.gh.Count(""))
	}
	if row := e.row(10); row.Status != state.StatusOK || row.FailCount != 0 {
		t.Fatalf("row during the pause = %+v", row)
	}
	if res := e.healthy(); res.OK != 1 || limited() != 0 || !e.clock.Now().Equal(until) { // 10 minutes in
		t.Fatalf("cycle at the end of the pause = %+v", res)
	}
	e.assertMirrored(10, u)
}

// One repository whose upstream hangs occupies one worker: the others are
// synced, and later cycles complete, while it is still stuck.
func TestHangingRepositoryDoesNotStallOthers(t *testing.T) {
	e := newEnv(t, func(s *settings) { s.workers = 2 })
	e.gh.AddInstallation(1, "acme")
	stuck := e.add(1, 10, "acme/stuck")
	others := map[int64]*fakeupstream.Repo{11: e.add(1, 11, "acme/a"), 12: e.add(1, 12, "acme/b"), 13: e.add(1, 13, "acme/c")}
	e.healthy()

	release, hung := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock() // also when the test fails, or the fake could not shut down
	var once sync.Once
	e.up.OnRequest(func(r fakeupstream.Request) {
		if strings.HasPrefix(r.Path, "/acme/stuck.git/") {
			once.Do(func() { close(hung) })
			<-release
		}
	})
	stuck.Commit("main", "never arrives in time")
	for _, u := range others {
		u.Commit("main", "arrives")
	}
	e.clock.Advance(poll)
	first := make(chan CycleResult, 1)
	go func() { first <- e.s.Cycle(context.Background()) }()
	<-hung
	e.eventually("the other repositories to be synced", func() bool {
		for id, u := range others {
			if !e.mirrored(id, u) || e.row(id).LastSuccessAt.Before(e.clock.Now()) {
				return false
			}
		}
		return true
	})
	// Later cycles run and complete while the first one is still waiting.
	for range 3 {
		for _, u := range others {
			u.Commit("main", "more")
		}
		res := e.healthy()
		if res.Dispatched != 3 || res.OK != 3 {
			t.Fatalf("cycle beside the stuck repository = %+v", res)
		}
	}
	for id, u := range others {
		e.assertMirrored(id, u)
	}
	st, err := e.s.Status(context.Background())
	if err != nil || st.InFlight != 1 || e.mirrored(10, stuck) {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	select {
	case res := <-first:
		t.Fatalf("the first cycle finished while its repository was stuck: %+v", res)
	default:
	}
	unblock()
	if res := <-first; res.OK != 4 || res.Failed != 0 {
		t.Fatalf("first cycle = %+v", res)
	}
	e.assertMirrored(10, stuck)
}

// Maintenance follows a sync that changed the repository, at most once a
// day; a sync that changed nothing does not trigger it.
func TestMaintenanceAtMostDaily(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	runs := func() float64 { return testutil.ToFloat64(e.metrics.Maintenance.WithLabelValues("ok")) }
	e.healthy()
	if runs() != 1 {
		t.Fatalf("maintenance runs after the first sync = %v", runs())
	}
	first := e.clock.Now()
	e.healthy() // nothing changed
	u.Commit("main", "same day")
	e.healthy()
	// One poll interval short of a day after the first run: not yet.
	e.clock.Set(first.Add(maintenanceInterval - 2*poll))
	u.Commit("main", "still the same day")
	e.healthy()
	if runs() != 1 {
		t.Fatalf("maintenance ran %v times within a day", runs())
	}
	// Exactly a day after it: due.
	u.Commit("main", "next day")
	e.healthy()
	if !e.clock.Now().Equal(first.Add(maintenanceInterval)) || runs() != 2 {
		t.Fatalf("maintenance runs exactly a day later = %v, want 2", runs())
	}
	e.healthy() // nothing changed
	if runs() != 2 {
		t.Fatal("maintenance ran without a change")
	}
	// A restart forgets the times: one extra run, never a deleting one.
	e.start()
	u.Commit("main", "after a restart")
	e.healthy()
	if runs() != 3 {
		t.Fatalf("maintenance runs after a restart = %v, want 3", runs())
	}
}

// Upstream moves between the listing and the fetch: the repository is
// synced again within the same cycle, without waiting or backing off.
func TestRepollWithinTheCycle(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	u.Commit("main", "seen by the listing")
	// The first ref advertisement of a sync belongs to ls-remote, the
	// second to the fetch.
	var adverts atomic.Int32
	e.up.OnRequest(func(r fakeupstream.Request) {
		if r.InfoRefs && adverts.Add(1) == 2 {
			u.Commit("main", "pushed during the sync")
		}
	})
	res := e.healthy()
	e.up.OnRequest(nil)
	// Two advertisements for the sync that was overtaken, one for the
	// re-sync that found the mirror current.
	if res.OK != 1 || adverts.Load() != 3 {
		t.Fatalf("cycle = %+v after %d ref advertisements, want 3", res, adverts.Load())
	}
	e.assertMirrored(10, u)
	if row := e.row(10); row.FailCount != 0 || !row.NextAttemptAt.IsZero() {
		t.Fatalf("row = %+v", row)
	}

	// An upstream that never holds still is left for the next cycle after
	// a bounded number of immediate re-syncs.
	adverts.Store(0)
	e.up.OnRequest(func(r fakeupstream.Request) {
		if r.InfoRefs {
			adverts.Add(1)
			u.Commit("main", "always one ahead")
		}
	})
	res = e.healthy()
	e.up.OnRequest(nil)
	if res.OK != 1 || adverts.Load() != 2*(maxRepolls+1) {
		t.Fatalf("cycle = %+v after %d ref advertisements, want %d", res, adverts.Load(), 2*(maxRepolls+1))
	}
	e.healthy()
	e.assertMirrored(10, u)
}
