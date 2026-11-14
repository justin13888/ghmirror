//go:build unix

package sched

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// loseState deletes the state DB and restarts, as after a lost volume
// snapshot or an operator's rm.
func (e *env) loseState() {
	e.t.Helper()
	if err := e.state.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.state = nil
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(e.layout.StateDB + suffix); err != nil && !os.IsNotExist(err) {
			e.t.Fatal(err)
		}
	}
	e.start()
}

// One installation answers 403 without any rate-limit signal (a missing
// permission), for good. That is a discovery error, never a pause: the
// other installations' new repositories are mirrored, everything known
// keeps syncing, and nothing is counted as missing.
func TestForbiddenInstallationDoesNotStopTheOthers(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	denied, tool := e.add(1, 10, "acme/app"), e.add(2, 20, "other/tool")
	e.add(2, 21, "other/leaving")
	e.healthy()

	e.gh.Inject(fakegithub.Fault{
		Endpoint: fakegithub.Repositories, Installation: 1, Times: -1,
		Status: 403, Message: "Resource not accessible by integration",
	})
	e.gh.RemoveRepo(21) // absent from a complete listing, while another one fails
	added := map[int64]*fakeupstream.Repo{}
	for i := range OrphanAfter + 2 {
		id := int64(30 + i)
		added[id] = e.add(2, id, "other/new-"+itoa(id))
		denied.Commit("main", "its installation cannot be listed")
		tool.Commit("main", "more")
		res := e.cycle()
		if res.Paused != "" || res.DiscoveryErr == nil || res.Completed || res.OK < 3 {
			t.Fatalf("cycle %d = %+v, want a discovery error, no pause, and syncs", i, res)
		}
		e.assertMirrored(id, added[id])
		e.assertMirrored(10, denied)
		e.assertMirrored(20, tool)
	}
	if !e.client.PausedUntil().IsZero() {
		t.Fatal("a 403 without a rate-limit signal started the global pause")
	}
	st, err := e.s.Status(context.Background())
	if err != nil || st.PausedReason != "" || !strings.Contains(st.DiscoveryError, "403") || !st.LastDiscoveryAt.Equal(t0.Add(poll)) {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	if got := testutil.ToFloat64(e.metrics.Discovery.WithLabelValues("incomplete")); got != OrphanAfter+2 {
		t.Errorf("incomplete discoveries counted = %v", got)
	}
	if !strings.Contains(e.logs.String(), `"msg":"discovery: cannot list an installation's repositories"`) ||
		!strings.Contains(e.logs.String(), `"installation_id":1`) {
		t.Error("the failing installation is not named in the log")
	}
	// Absence counted for nothing while a listing was missing.
	if row := e.row(21); row.MissingCount != 0 || !row.Status.Syncable() || !row.OrphanedAt.IsZero() {
		t.Fatalf("repository absent while another listing failed = %+v", row)
	}
	if row := e.row(10); row.MissingCount != 0 || row.Status != state.StatusOK {
		t.Fatalf("repository of the failing installation = %+v", row)
	}
	e.gh.ClearFaults()
	for range OrphanAfter {
		e.cycle()
	}
	if e.status(21) != state.StatusOrphaned || e.status(10) != state.StatusOK {
		t.Fatalf("with every listing complete: %s / %s", e.status(21), e.status(10))
	}
}

// A repository that one complete listing missed keeps being fetched while
// discovery is incomplete afterwards: only being orphaned stops syncing.
func TestMissedOnceKeepsSyncing(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	e.gh.RemoveRepo(10)
	e.cycle()
	if row := e.row(10); row.MissingCount != 1 {
		t.Fatalf("after one listing without it = %+v", row)
	}
	// It is back, but GitHub's listings fail from now on.
	e.gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Installations, Status: 500, Times: -1})
	e.clock.Advance(MaxBackoff)
	for i := range 3 {
		u.Commit("main", "while discovery is down")
		if res := e.cycle(); res.DiscoveryErr == nil || res.OK != 1 {
			t.Fatalf("cycle %d = %+v", i, res)
		}
		e.assertMirrored(10, u)
	}
	if row := e.row(10); row.MissingCount != 1 || row.Status != state.StatusOK {
		t.Fatalf("row = %+v", row)
	}
}

// The state DB is lost while an installation is suspended. Its directories
// cannot be matched to anything GitHub lists; they are held, not counted
// towards orphaning, until every installation can be listed again.
func TestStateLossWhileSuspendedHoldsAdoptedDirectories(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	app, tool := e.add(1, 10, "acme/app"), e.add(2, 20, "other/tool")
	e.healthy()
	e.gh.Suspend(2)
	e.loseState()
	for range OrphanAfter + 2 {
		app.Commit("main", "more")
		e.healthy()
	}
	e.assertMirrored(10, app)
	row := e.row(20)
	if row.InstallationID != 0 || row.Status != state.StatusPending || row.MissingCount != 0 || !row.OrphanedAt.IsZero() || !e.hasDir(20) {
		t.Fatalf("directory of the suspended installation = %+v", row)
	}
	e.gh.Unsuspend(2)
	tool.Commit("main", "after the suspension")
	e.healthy()
	if row := e.row(20); row.Status != state.StatusOK || row.FullName != "other/tool" || row.InstallationID != 2 {
		t.Fatalf("after unsuspending = %+v", row)
	}
	e.assertMirrored(20, tool)
}

// Retention deletes by age, so it needs a clock it can trust: a complete
// discovery shortly before, on the same clock. A clock two years ahead
// while GitHub is unreachable deletes nothing; a clock set back does not
// strand a repository behind an attempt scheduled in what is now the future.
func TestClockJumpsDeleteNothing(t *testing.T) {
	e := newEnv(t, func(s *settings) { s.retention = 30 * day })
	e.gh.AddInstallation(1, "acme")
	app := e.add(1, 10, "acme/app")
	e.add(1, 11, "acme/gone")
	app.Commit("topic", "old")
	e.healthy()
	app.ForcePush("topic", "new")
	e.healthy()
	e.gh.RemoveRepo(11)
	for range OrphanAfter {
		e.cycle()
	}
	passes := func() float64 {
		return testutil.ToFloat64(e.metrics.RetentionPasses.WithLabelValues("ok")) +
			testutil.ToFloat64(e.metrics.RetentionPasses.WithLabelValues("error"))
	}
	intact := func(when string) {
		t.Helper()
		if len(e.history(10).archives) != 1 || !e.hasDir(11) || e.status(11) != state.StatusOrphaned {
			t.Fatalf("%s: archives=%d dir=%v status=%s", when, len(e.history(10).archives), e.hasDir(11), e.status(11))
		}
	}
	intact("before")
	before, sane := passes(), e.clock.Now()

	// Two years ahead, GitHub unreachable.
	e.gh.Inject(fakegithub.Fault{Status: 500, Times: -1})
	e.clock.Advance(2 * 365 * day)
	for range 3 {
		if res := e.cycle(); res.DiscoveryErr == nil {
			t.Fatal("discovery succeeded against an unreachable GitHub")
		}
	}
	intact("clock two years ahead, GitHub unreachable")
	if passes() != before || testutil.ToFloat64(e.metrics.RemovedRepos) != 0 ||
		!strings.Contains(e.logs.String(), "retention postponed") {
		t.Fatalf("a retention pass ran on an unvouched clock (%v passes, before %v)", passes(), before)
	}

	// The clock is corrected and GitHub is back: still inside the window.
	e.gh.ClearFaults()
	e.clock.Set(sane)
	e.healthy()
	e.healthy()
	intact("clock corrected")

	// A failing repository has its next attempt scheduled; then the clock
	// is set back a year.
	app.Rename("acme/elsewhere")
	if res := e.cycle(); res.Failed != 1 {
		t.Fatalf("cycle = %+v", res)
	}
	next := e.row(10).NextAttemptAt
	e.clock.Set(sane.Add(-365 * day))
	app.Rename("acme/app")
	res := e.cycle()
	if !next.After(e.clock.Now().Add(MaxBackoff)) || res.OK != 1 || res.DiscoveryErr != nil {
		t.Fatalf("cycle after the clock was set back = %+v (next attempt was %v)", res, next)
	}
	e.cycle()
	intact("clock a year behind")
	// And with the clock right again, past the window, the pass does run.
	e.clock.Set(sane.Add(31 * day))
	e.healthy()
	if e.hasDir(11) || e.status(11) != state.StatusExpired || len(e.history(10).archives) != 0 {
		t.Fatal("retention did not run once the clock was vouched for")
	}
}

// A repository queued before the disk guard trips, or before the global
// pause starts, is not fetched when its turn comes.
func TestQueuedRepositoryIsNotFetchedOnceFetchingStops(t *testing.T) {
	for _, reason := range []string{retention.PauseReason, PauseRateLimit} {
		t.Run(reason, func(t *testing.T) {
			e := newEnv(t, func(s *settings) { s.workers = 1 })
			e.gh.AddInstallation(1, "acme")
			repos := map[string]*fakeupstream.Repo{"/acme/a": e.add(1, 10, "acme/a"), "/acme/b": e.add(1, 11, "acme/b")}
			e.healthy()
			for _, u := range repos {
				u.Commit("main", "to be fetched")
			}
			release, hung := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var once sync.Once
			e.up.OnRequest(func(fakeupstream.Request) {
				once.Do(func() {
					close(hung)
					<-release
				})
			})
			seen := len(e.up.Requests())
			e.clock.Advance(poll)
			done := make(chan CycleResult, 1)
			go func() { done <- e.s.Cycle(context.Background()) }()
			<-hung // one repository holds the only worker, the other is queued
			if reason == retention.PauseReason {
				e.free.Store(0)
			} else {
				e.gh.Inject(fakegithub.Fault{Status: 429, Header: map[string]string{"Retry-After": "60"}})
				if _, err := e.client.Installations(context.Background()); err == nil || e.client.PausedUntil().IsZero() {
					t.Fatalf("the global pause did not start: %v", err)
				}
			}
			unblock()
			res := <-done
			if res.OK != 1 || res.Skipped != 1 || res.Failed != 0 {
				t.Fatalf("cycle = %+v, want one synced and one skipped", res)
			}
			fetched := map[string]bool{}
			for _, r := range e.up.Requests()[seen:] {
				name, _, _ := strings.Cut(r.Path, ".git/")
				fetched[name] = true
			}
			if len(fetched) != 1 {
				t.Fatalf("repositories fetched = %v, want only the one that already had the worker", fetched)
			}
			e.up.OnRequest(nil)
			e.free.Store(500)
			e.clock.Advance(time.Minute)
			e.healthy()
			e.assertMirrored(10, repos["/acme/a"])
			e.assertMirrored(11, repos["/acme/b"])
		})
	}
}

// The disk fills up while a repository is being fetched: the sync is
// recorded, the repack is not run, and it is still owed afterwards.
func TestNoMaintenanceWhenTheDiskFillsDuringTheSync(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	runs := func() float64 { return testutil.ToFloat64(e.metrics.Maintenance.WithLabelValues("ok")) }
	e.start() // forget that it was maintained a moment ago
	u.Commit("main", "arrives as the disk fills")
	e.up.OnRequest(func(r fakeupstream.Request) {
		if r.Command == "fetch" {
			e.free.Store(0)
		}
	})
	res := e.cycle()
	e.up.OnRequest(nil)
	if res.OK != 1 || runs() != 1 {
		t.Fatalf("cycle = %+v, %v maintenance runs; want the sync and no repack", res, runs())
	}
	e.assertMirrored(10, u)
	e.free.Store(500)
	u.Commit("main", "with room again")
	e.healthy()
	if runs() != 2 {
		t.Fatalf("maintenance runs once there is room = %v, want 2", runs())
	}
}

// A volume that cannot be measured even once: nothing is fetched, under a
// reason of its own, until a measurement succeeds. A later failure leaves
// the last answer standing.
func TestUnmeasurableDiskFailsClosed(t *testing.T) {
	e := newEnv(t)
	e.probeFails.Store(true)
	e.start() // a guard that has never measured
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	for range 2 {
		res := e.cycle()
		if res.Paused != retention.PauseUnknown || res.Dispatched != 0 || res.Completed {
			t.Fatalf("cycle with an unmeasurable disk = %+v", res)
		}
	}
	st, err := e.s.Status(context.Background())
	if err != nil || st.PausedReason != retention.PauseUnknown || len(e.dirs()) != 0 {
		t.Fatalf("Status = %+v, %v; dirs %v", st, err, e.dirs())
	}
	if got := testutil.ToFloat64(e.metrics.Paused.WithLabelValues(retention.PauseUnknown)); got != 1 {
		t.Errorf("paused{reason=disk_unknown} = %v", got)
	}
	if got := testutil.ToFloat64(e.metrics.DiskProbeErrors); got < 2 {
		t.Errorf("probe errors counted = %v", got)
	}
	e.probeFails.Store(false)
	e.healthy()
	e.assertMirrored(10, u)
	e.probeFails.Store(true)
	u.Commit("main", "the probe fails again")
	e.healthy()
	e.assertMirrored(10, u)
}
