//go:build unix

package sched

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// A repository excluded by a glob, by the archived or fork switch, or not
// granted to the App is never cloned: no directory is ever created for it
// and git never asks upstream about it.
func TestAcceptance_FilterNeverClones(t *testing.T) {
	e := newEnv(t, func(s *settings) {
		s.exclude = []string{"acme/secret-*", "*/private"}
		s.skipArchived, s.skipForks = true, true
	})
	e.gh.AddInstallation(1, "acme")
	app := e.add(1, 10, "acme/app")
	e.add(1, 11, "Acme/Secret-Plans") // globs match the lower-cased name
	e.add(1, 12, "acme/private")
	e.add(1, 13, "acme/old")
	e.add(1, 14, "acme/forked")
	e.gh.UpdateRepo(13, func(r *fakegithub.Repo) { r.Archived = true })
	e.gh.UpdateRepo(14, func(r *fakegithub.Repo) { r.Fork = true })
	// Exists upstream, but the App was never granted access to it.
	e.up.Create("acme/not-granted").Commit("main", "invisible")

	for range 4 {
		app.Commit("main", "more")
		e.healthy()
	}
	e.assertMirrored(10, app)
	if got := e.dirs(); !slices.Equal(got, []string{"10.git"}) {
		t.Fatalf("repository directories = %v, want only 10.git", got)
	}
	for _, id := range []int64{11, 12, 13, 14} {
		if row := e.row(id); row.Status != state.StatusSkipped || !row.LastSyncAt.IsZero() {
			t.Errorf("repository %d = %+v, want skipped and never synced", id, row)
		}
	}
	rows, err := e.state.ListRepos(context.Background(), state.ListFilter{})
	if err != nil || len(rows) != 5 {
		t.Fatalf("state has %d repositories, want 5 (the not-granted one is unknown): %v", len(rows), err)
	}
	for _, p := range e.up.Paths() {
		if !strings.HasPrefix(p, "/acme/app.git/") {
			t.Fatalf("upstream was asked for %s", p)
		}
	}

	// The filter is applied to renames too: a mirrored repository that
	// starts matching an exclude glob is no longer fetched, and keeps its
	// data.
	hits := e.upstreamHits("acme/app")
	e.gh.UpdateRepo(10, func(r *fakegithub.Repo) { r.FullName = "acme/secret-app" })
	app.Rename("acme/secret-app")
	e.healthy()
	e.healthy()
	if e.status(10) != state.StatusSkipped || !e.hasDir(10) || e.row(10).OrphanedAt.IsZero() {
		t.Fatalf("after being filtered: %+v", e.row(10))
	}
	if e.upstreamHits("acme/app") != hits || e.upstreamHits("acme/secret-app") != 0 {
		t.Fatal("a filtered repository was fetched")
	}

	// A skipped repository that leaves the listing stays what it is: it is
	// not counted as missing and its retention clock is not restarted.
	before := e.row(10)
	e.gh.RemoveRepo(10)
	e.gh.RemoveRepo(12)
	for range OrphanAfter + 2 {
		e.healthy()
	}
	for _, id := range []int64{10, 12} {
		row := e.row(id)
		if row.Status != state.StatusSkipped || row.MissingCount != 0 {
			t.Errorf("skipped repository %d after leaving the listing = %+v", id, row)
		}
	}
	if got := e.row(10); !got.OrphanedAt.Equal(before.OrphanedAt) || !e.hasDir(10) {
		t.Fatalf("retention clock of the filtered repository moved: %+v", got)
	}
}

// Below min_free nothing is fetched or maintained, the mirrors stay
// readable, the retention pass runs at once, and syncing resumes by itself
// when space returns.
func TestAcceptance_DiskGuard(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	e.assertMirrored(10, u)
	passes := func() float64 { return testutil.ToFloat64(e.metrics.RetentionPasses.WithLabelValues("ok")) }
	maintained := func() float64 { return testutil.ToFloat64(e.metrics.Maintenance.WithLabelValues("ok")) }
	paused := func() float64 {
		return testutil.ToFloat64(e.metrics.Paused.WithLabelValues(retention.PauseReason))
	}
	if passes() != 1 || paused() != 0 {
		t.Fatalf("before: %v retention passes, paused gauge %v", passes(), paused())
	}

	before := u.Rev("refs/heads/main")
	u.Commit("main", "arrives while the disk is full")
	e.free.Store(99) // 9.9% of 1000, under the 10% threshold
	hits, maint := e.up.Hits(), maintained()
	for i := range 3 {
		res := e.cycle()
		if res.Paused != retention.PauseReason || res.Dispatched != 0 || res.Completed {
			t.Fatalf("cycle %d with a full disk = %+v", i, res)
		}
	}
	if e.up.Hits() != hits {
		t.Fatalf("upstream was contacted %d times while the guard was tripped", e.up.Hits()-hits)
	}
	if maintained() != maint {
		t.Fatal("maintenance ran while the guard was tripped")
	}
	// Tripping starts a retention pass at once, a day early; it does not
	// start one per cycle.
	if passes() != 2 {
		t.Fatalf("retention passes after the guard tripped = %v, want 2", passes())
	}
	st, err := e.s.Status(context.Background())
	if err != nil || st.PausedReason != retention.PauseReason || st.DiskFree != 99 || st.DiskTotal != 1000 {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	if paused() != 1 || testutil.ToFloat64(e.metrics.DiskFree) != 99 || testutil.ToFloat64(e.metrics.DiskTotal) != 1000 {
		t.Fatal("disk metrics do not show the tripped guard")
	}
	// Serving continues: the mirror answers reads, with the old tip.
	if got, err := e.gitIn(10, "rev-parse", "refs/heads/main"); err != nil || got != before {
		t.Fatalf("mirror while paused: %q, %v", got, err)
	}
	if e.status(10) != state.StatusOK {
		t.Fatalf("status while paused = %s", e.status(10))
	}

	// Space returns: the same scheduler resumes, no restart.
	e.free.Store(100)
	if res := e.healthy(); res.OK != 1 {
		t.Fatalf("cycle after space returned = %+v", res)
	}
	e.assertMirrored(10, u)
	if paused() != 0 {
		t.Fatal("paused gauge still set")
	}
}

// Installation tokens expire and are revoked while the mirror runs, between
// cycles and in the middle of one; no sync is recorded as failed.
func TestAcceptance_TokenExpiry(t *testing.T) {
	// One worker, so that "the token in use is revoked" below means the
	// token of the repository being synced and of no other.
	e := newEnv(t, func(s *settings) { s.workers = 1 })
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	repos := map[int64]*fakeupstream.Repo{
		10: e.add(1, 10, "acme/app"), 11: e.add(1, 11, "acme/lib"), 20: e.add(2, 20, "other/tool"),
	}
	step := func(label string) {
		t.Helper()
		for _, u := range repos {
			u.Commit("main", label)
		}
		res := e.healthy()
		if res.OK != len(repos) || res.Skipped != 0 {
			t.Fatalf("%s: cycle = %+v\n%s", label, res, e.logs.String())
		}
		for id, u := range repos {
			e.assertMirrored(id, u)
			if row := e.row(id); row.Status != state.StatusOK || row.FailCount != 0 || row.LastError != "" {
				t.Fatalf("%s: repository %d = %+v", label, id, row)
			}
		}
	}
	step("first")

	// Natural expiry: three hours of cycles against one-hour tokens.
	for range 5 {
		e.clock.Advance(40 * time.Minute)
		step("as time passes")
	}
	if n := len(e.gh.Tokens()); n < 6 {
		t.Fatalf("only %d tokens were issued in three hours for two installations", n)
	}

	// Short-lived tokens: every cycle starts with an expired one.
	e.gh.SetTokenLifetime(time.Minute)
	e.gh.RevokeTokens()
	step("revoked between cycles")
	step("short-lived")
	e.gh.SetTokenLifetime(time.Hour)
	step("back to an hour")

	// Revoked in the middle of a cycle: right after git's first
	// authenticated request, every token stops working, the one that
	// request used included. The sync in flight gets a 401 for its next
	// request, the others start with a dead token; each refreshes once.
	for range 3 {
		var once sync.Once
		var revoked atomic.Bool
		e.up.OnRequest(func(fakeupstream.Request) {
			once.Do(func() {
				e.gh.RevokeTokens()
				revoked.Store(true)
			})
		})
		issued := len(e.gh.Tokens())
		step("revoked mid-cycle")
		e.up.OnRequest(nil)
		if !revoked.Load() || len(e.gh.Tokens()) < issued+2 {
			t.Fatalf("revoked=%v, %d new tokens; want both installations to have refreshed",
				revoked.Load(), len(e.gh.Tokens())-issued)
		}
	}
	step("afterwards")

	if got := testutil.ToFloat64(e.metrics.SyncOutcomes.WithLabelValues(outcomeError)); got != 0 {
		t.Fatalf("%v syncs were counted as failed", got)
	}
	e.assertNoTokenAnywhere()
}

// A failed, partial or inconsistent listing orphans nothing and deletes
// nothing, however often it happens.
func TestAcceptance_ApiFailureNoOrphan(t *testing.T) {
	limited := map[string]string{"Retry-After": "1"}
	exhausted := map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1"}
	cases := map[string]fakegithub.Fault{
		"installations 500":       {Endpoint: fakegithub.Installations, Status: 500},
		"installations timeout":   {Endpoint: fakegithub.Installations, Hang: true},
		"repositories 502":        {Endpoint: fakegithub.Repositories, Status: 502},
		"repositories 404":        {Endpoint: fakegithub.Repositories, Status: 404},
		"5xx mid-pagination":      {Endpoint: fakegithub.Repositories, Page: 2, Status: 503},
		"timeout mid-pagination":  {Endpoint: fakegithub.Repositories, Page: 2, Hang: true},
		"dropped mid-pagination":  {Endpoint: fakegithub.Repositories, Page: 2, Drop: true},
		"partial page":            {Endpoint: fakegithub.Repositories, Page: 1, OmitLast: 60},
		"empty page":              {Endpoint: fakegithub.Repositories, Page: 1, OmitLast: 100},
		"partial last page":       {Endpoint: fakegithub.Repositories, Page: 2, OmitLast: 3},
		"total_count too high":    {Endpoint: fakegithub.Repositories, TotalCountDelta: 2},
		"total_count too low":     {Endpoint: fakegithub.Repositories, TotalCountDelta: -103},
		"total_count zero":        {Endpoint: fakegithub.Repositories, TotalCountDelta: -105},
		"garbage":                 {Endpoint: fakegithub.Repositories, Garbage: true},
		"rate limit retry-after":  {Endpoint: fakegithub.Repositories, Page: 2, Status: 429, Header: limited},
		"rate limit exhausted":    {Endpoint: fakegithub.Installations, Status: 403, Header: exhausted},
		"rate limit without hint": {Endpoint: fakegithub.Repositories, Status: 429},
		"403 that is no limit":    {Endpoint: fakegithub.Repositories, Status: 403},
		"app count mismatch":      {Endpoint: fakegithub.App, TotalCountDelta: 1},
		"app 500":                 {Endpoint: fakegithub.App, Status: 500},
	}
	for name, fault := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(s *settings) {
				s.include = []string{"acme/app-*"}
				if fault.Hang {
					// The only cases that wait for real time: the client
					// has to give up on a request that never answers.
					s.apiTimeout = 500 * time.Millisecond
				}
			})
			e.gh.AddInstallation(1, "acme")
			// Two pages: 100 filtered repositories, then the mirrored ones.
			for i := range 100 {
				e.gh.AddRepo(1, fakegithub.Repo{ID: int64(1000 + i), FullName: "acme/filler-" + itoa(int64(i))})
			}
			ups := map[int64]*fakeupstream.Repo{}
			for i := range 3 {
				id := int64(10 + i)
				ups[id] = e.add(1, id, "acme/app-"+itoa(id))
			}
			e.healthy()

			fault.Times = -1
			e.gh.Inject(fault)
			for i := range OrphanAfter + 1 {
				// Long enough for every rate-limit pause to be over, so
				// that each cycle really asks again.
				e.clock.Advance(2 * time.Hour)
				res := e.cycle()
				if res.DiscoveryErr == nil || res.Completed || res.Failed != 0 {
					t.Fatalf("cycle %d = %+v, want an incomplete discovery and no failed sync", i, res)
				}
			}
			counts, err := e.state.CountByStatus(context.Background())
			if err != nil || counts[state.StatusOK] != 3 || counts[state.StatusSkipped] != 100 || len(counts) != 2 {
				t.Fatalf("statuses after the failures = %v, %v", counts, err)
			}
			for id, u := range ups {
				if row := e.row(id); row.MissingCount != 0 || !row.OrphanedAt.IsZero() || row.FailCount != 0 {
					t.Errorf("repository %d = %+v", id, row)
				}
				if !e.hasDir(id) || !e.mirrored(id, u) {
					t.Errorf("repository %d lost its mirror", id)
				}
			}
			if got := testutil.ToFloat64(e.metrics.Discovery.WithLabelValues("incomplete")); got != OrphanAfter+1 {
				t.Errorf("incomplete discoveries counted = %v", got)
			}
			st, err := e.s.Status(context.Background())
			if err != nil || st.DiscoveryError == "" || !st.LastCycleAt.Equal(t0.Add(poll)) {
				t.Errorf("Status = %+v, %v", st, err)
			}

			// GitHub recovers: discovery is complete again and nothing was
			// ever counted as missing.
			e.gh.ClearFaults()
			e.clock.Advance(2 * time.Hour)
			for _, u := range ups {
				u.Commit("main", "after the outage")
			}
			e.healthy()
			for id, u := range ups {
				e.assertMirrored(id, u)
			}
		})
	}
}
