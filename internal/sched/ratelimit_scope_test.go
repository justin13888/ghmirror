//go:build unix

package sched

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// A primary rate limit belongs to the credential that used its quota up
// (docs/spec/03-sync.md). When installation A's token runs out, nothing is
// paused for installation B: its repositories are discovered and synced in
// every cycle, A's listing is not asked for again before the reset GitHub
// named, nothing of A is counted as missing meanwhile, and A is listed
// again, and its new repository mirrored, in the first cycle after the reset.
func TestPrimaryRateLimitOfOneInstallationDoesNotStopAnother(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	a, b := e.add(1, 10, "acme/app"), e.add(2, 20, "other/tool")
	e.healthy()

	// The next cycle runs one poll interval from now; the quota of A's
	// token comes back ten minutes after that.
	limitedAt := e.clock.Now().Add(poll)
	reset := limitedAt.Add(10 * time.Minute)
	e.gh.Inject(fakegithub.Fault{
		Endpoint: fakegithub.Repositories, Installation: 1,
		Status: 403, Message: "API rate limit exceeded for installation ID 1.",
		Header: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset.Unix(), 10)},
	})
	aNew := e.add(1, 11, "acme/new")
	globally := func() float64 { return testutil.ToFloat64(e.metrics.Paused.WithLabelValues(PauseRateLimit)) }

	for i := 0; e.clock.Now().Add(poll).Before(reset); i++ { // the limit is hit, then 2, 4, 6, 8 minutes in
		bNew := e.add(2, int64(30+i), "other/new-"+itoa(int64(30+i)))
		a.Commit("main", "while its installation is limited")
		b.Commit("main", "more")
		e.gh.ResetCalls()
		res := e.cycle()

		if res.Paused != "" || globally() != 0 || !e.client.PausedUntil().IsZero() {
			t.Fatalf("cycle %d: one installation's limit paused everything: %+v", i, res)
		}
		var limited *github.RateLimitError
		if !errors.As(res.DiscoveryErr, &limited) || limited.Scope != github.ScopeInstallation(1) || !limited.Until.Equal(reset) {
			t.Fatalf("cycle %d: discovery error = %v, want installation 1 limited until %s", i, res.DiscoveryErr, reset)
		}
		// B: listed, its new repository mirrored at once, the known one synced.
		e.assertMirrored(int64(30+i), bNew)
		e.assertMirrored(20, b)
		// A: asked once (the request that hit the limit), then left alone.
		wantListings := 1 // B's
		if i == 0 {
			wantListings = 2
		}
		if got := e.gh.Count(fakegithub.Repositories); got != wantListings {
			t.Fatalf("cycle %d: %d repository listings requested, want %d", i, got, wantListings)
		}
		if e.hasRow(11) {
			t.Fatalf("cycle %d: a repository of the limited installation was discovered without a listing", i)
		}
		// What is already mirrored keeps syncing: git does not spend the
		// API quota, and the cached token is still good.
		e.assertMirrored(10, a)
		if row := e.row(10); row.Status != state.StatusOK || row.MissingCount != 0 || row.FailCount != 0 {
			t.Fatalf("cycle %d: known repository of the limited installation = %+v", i, row)
		}
		if res.Failed != 0 {
			t.Fatalf("cycle %d: %+v", i, res)
		}
	}

	// The reset GitHub named has come: A is listed again, by itself.
	e.gh.ResetCalls()
	res := e.healthy()
	if !e.clock.Now().Equal(reset) {
		t.Fatalf("the cycle after the limit ran at %s, want %s", e.clock.Now(), reset)
	}
	if got := e.gh.Count(fakegithub.Repositories); got != 2 || res.Paused != "" {
		t.Fatalf("after the reset: %d repository listings, %+v", got, res)
	}
	e.assertMirrored(11, aNew)
	e.assertMirrored(10, a)
	e.assertNoTokenAnywhere()
}
