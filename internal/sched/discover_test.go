//go:build unix

package sched

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

func (e *env) resolves(ref string, id int64) {
	e.t.Helper()
	got, err := e.state.Resolve(context.Background(), ref)
	if err != nil || got.ID != id {
		e.t.Fatalf("Resolve(%s) = %d, %v; want %d", ref, got.ID, err, id)
	}
}

// A rename and a transfer keep the one mirror, keep syncing it from the
// new location, and leave the old names resolving.
func TestRenameAndTransferKeepOneMirror(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	first := e.history(10)

	e.gh.UpdateRepo(10, func(r *fakegithub.Repo) { r.FullName = "acme/App-Renamed" })
	u.Rename("acme/App-Renamed")
	u.Commit("main", "after the rename")
	e.healthy()
	e.assertMirrored(10, u)
	if row := e.row(10); row.FullName != "acme/App-Renamed" || row.InstallationID != 1 || row.Status != state.StatusOK {
		t.Fatalf("row after the rename = %+v", row)
	}
	e.resolves("acme/app", 10)
	e.resolves("acme/app-renamed", 10)

	e.gh.TransferRepo(10, 2, "other/moved")
	u.Rename("other/moved")
	u.Commit("main", "after the transfer")
	e.healthy()
	e.assertMirrored(10, u)
	if row := e.row(10); row.FullName != "other/moved" || row.InstallationID != 2 || row.MissingCount != 0 {
		t.Fatalf("row after the transfer = %+v", row)
	}
	for _, name := range []string{"acme/app", "acme/app-renamed", "other/moved", "OTHER/Moved"} {
		e.resolves(name, 10)
	}
	if got := e.dirs(); !slices.Equal(got, []string{"10.git"}) {
		t.Fatalf("directories = %v, want the one mirror", got)
	}
	if h := e.history(10); len(h.snaps) != len(first.snaps)+2 {
		t.Fatalf("snapshots = %d, want the history to continue from %d", len(h.snaps), len(first.snaps))
	}

	// Another repository takes the old name: it wins the name, and the
	// first one is still reachable by its ID.
	newcomer := e.add(1, 11, "acme/app")
	e.healthy()
	e.assertMirrored(11, newcomer)
	e.resolves("acme/app", 11)
	e.resolves("acme/app~10", 10)
	e.resolves("other/moved", 10)
}

func TestOrphanAndReappear(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u, keep := e.add(1, 10, "acme/app"), e.add(1, 11, "acme/keep")
	e.healthy()
	e.gh.RemoveRepo(10)
	hits := e.upstreamHits("acme/app")

	// Two complete listings without it, with failed listings in between
	// that count for nothing. Until it is orphaned it is still fetched (and
	// refused: GitHub no longer grants it).
	e.cycle()
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Repositories, Status: 500, Times: 3})
	for range 3 {
		if res := e.cycle(); res.DiscoveryErr == nil {
			t.Fatal("the injected failure did not reach discovery")
		}
	}
	e.cycle()
	if row := e.row(10); !row.Status.Syncable() || row.MissingCount != 2 || !row.OrphanedAt.IsZero() || row.FailCount == 0 {
		t.Fatalf("after two complete listings = %+v", row)
	}
	// The third one orphans it; the data stays.
	e.cycle()
	row := e.row(10)
	if row.Status != state.StatusOrphaned || !row.OrphanedAt.Equal(e.clock.Now()) || !e.hasDir(10) {
		t.Fatalf("after three complete listings = %+v", row)
	}
	for range 5 {
		e.healthy()
	}
	if got := e.row(10); got.Status != state.StatusOrphaned || !got.OrphanedAt.Equal(row.OrphanedAt) {
		t.Fatalf("orphan changed while it stayed away: %+v", got)
	}
	if e.upstreamHits("acme/app") != hits {
		t.Fatal("a repository missing from the listing was fetched")
	}
	e.resolves("acme/app", 10) // still served

	// It reappears with new commits: one listing brings it back.
	u.Commit("main", "while it was away")
	e.gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	e.healthy()
	if row := e.row(10); row.Status != state.StatusOK || row.MissingCount != 0 || !row.OrphanedAt.IsZero() {
		t.Fatalf("after reappearing = %+v", row)
	}
	e.assertMirrored(10, u)
	e.assertMirrored(11, keep)

	// Missing once or twice and back: the count starts over.
	e.gh.RemoveRepo(10)
	e.cycle()
	e.cycle()
	e.gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	e.clock.Advance(MaxBackoff)
	e.healthy()
	if row := e.row(10); row.Status != state.StatusOK || row.MissingCount != 0 {
		t.Fatalf("back after two listings: %+v", row)
	}
	e.gh.RemoveRepo(10)
	e.cycle()
	e.cycle()
	if row := e.row(10); !row.Status.Syncable() || row.MissingCount != 2 {
		t.Fatalf("the missing count did not start over: %+v", row)
	}

	// An uninstalled App is a complete listing without the installation.
	e.gh.RemoveInstallation(1)
	for range OrphanAfter {
		e.cycle()
	}
	if e.status(10) != state.StatusOrphaned || e.status(11) != state.StatusOrphaned || !e.hasDir(11) {
		t.Fatalf("after the App was uninstalled: %s / %s", e.status(10), e.status(11))
	}
}

func TestSuspendedInstallation(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	u, other := e.add(1, 10, "acme/app"), e.add(2, 20, "other/tool")
	e.healthy()

	e.gh.Suspend(1)
	u.Commit("main", "while suspended")
	other.Commit("main", "not suspended")
	hits := e.upstreamHits("acme/app")
	e.gh.ResetCalls()
	for range 5 {
		if res := e.healthy(); res.Dispatched != 1 {
			t.Fatalf("cycle with a suspended installation = %+v", res)
		}
	}
	if row := e.row(10); row.Status != state.StatusSuspended || row.MissingCount != 0 || !row.OrphanedAt.IsZero() {
		t.Fatalf("suspended repository = %+v", row)
	}
	if e.upstreamHits("acme/app") != hits || !e.hasDir(10) {
		t.Fatal("a suspended repository was fetched or removed")
	}
	// No token is requested for a suspended installation: GitHub answers
	// that with a 403, which would start the rate-limit pause.
	if e.gh.Count(fakegithub.AccessTokens) != 0 || !e.client.PausedUntil().IsZero() {
		t.Fatalf("token requests while suspended: %+v", e.gh.Calls())
	}
	e.assertMirrored(20, other)
	if got := testutil.ToFloat64(e.metrics.Repos.WithLabelValues("suspended")); got != 1 {
		t.Errorf("repos{status=suspended} = %v", got)
	}

	e.gh.Unsuspend(1)
	e.healthy()
	if row := e.row(10); row.Status != state.StatusOK || row.FailCount != 0 {
		t.Fatalf("after unsuspending = %+v", row)
	}
	e.assertMirrored(10, u)
}

// 1,000 repositories cost thirteen API calls on the first cycle and twelve
// afterwards, and an unchanged listing writes nothing.
func TestDiscoveryOfAThousandRepositories(t *testing.T) {
	e := newEnv(t, func(s *settings) { s.include = []string{"acme/app"} })
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 1, "acme/app")
	for i := 2; i <= 1000; i++ {
		e.gh.AddRepo(1, fakegithub.Repo{ID: int64(i), FullName: fmt.Sprintf("acme/repo-%d", i), Fork: i%2 == 0})
	}
	e.healthy()
	if n := e.gh.Count(""); n != 13 {
		t.Fatalf("API calls in the first cycle = %d, want 13", n)
	}
	counts, err := e.state.CountByStatus(context.Background())
	if err != nil || counts[state.StatusSkipped] != 999 || counts[state.StatusOK] != 1 {
		t.Fatalf("statuses = %v, %v", counts, err)
	}
	e.gh.ResetCalls()
	started := time.Now()
	e.healthy()
	if n := e.gh.Count(""); n != 12 {
		t.Fatalf("API calls in the second cycle = %d, want 12 (the token is cached)", n)
	}
	t.Logf("second cycle over 1,000 repositories took %v", time.Since(started))
	if got := e.dirs(); !slices.Equal(got, []string{"1.git"}) {
		t.Fatalf("directories = %v", got)
	}
	e.assertMirrored(1, u)
	st, err := e.s.Status(context.Background())
	if err != nil || st.Counts[state.StatusSkipped] != 999 || !st.LastDiscoveryAt.Equal(e.clock.Now()) || st.InFlight != 0 {
		t.Fatalf("Status = %+v, %v", st, err)
	}
}

func TestFilter(t *testing.T) {
	for _, bad := range [][]string{{"[a-"}, {"acme/[]"}, {"a\\"}} {
		if _, err := NewFilter(bad, nil, false, false); err == nil {
			t.Errorf("include %q accepted", bad)
		}
		if _, err := NewFilter([]string{"*/*"}, bad, false, false); err == nil {
			t.Errorf("exclude %q accepted", bad)
		}
	}
	f, err := NewFilter([]string{"Acme/*", "other/tool-?"}, []string{"acme/secret*", "*/x"}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"acme/app": true, "ACME/App": true, "acme/secret": false, "Acme/SECRET-plans": false, "acme/x": false,
		"other/tool-1": true, "other/tool-12": false, "other/x": false, "third/app": false, "acme": false,
		"acme/a/b": false, "": false,
	} {
		if got := f.Match(name, false, false); got != want {
			t.Errorf("Match(%q) = %v, want %v", name, got, want)
		}
	}
	if f.Match("acme/app", true, false) || f.Match("acme/app", false, true) {
		t.Error("archived or fork matched with the switches on")
	}
	open, err := NewFilter([]string{"*/*"}, nil, false, false)
	if err != nil || !open.Match("acme/app", true, true) {
		t.Errorf("archived fork with the switches off: %v", err)
	}
	if (Filter{}).Match("acme/app", false, false) {
		t.Error("the zero filter includes something")
	}
	// A pattern that cannot be evaluated fails closed.
	broken := Filter{include: []string{"*/*"}, exclude: []string{"[a-"}}
	if broken.Match("acme/app", false, false) {
		t.Error("a broken exclude pattern let the repository through")
	}
	if (Filter{include: []string{"[a-"}}).Match("acme/app", false, false) {
		t.Error("a broken include pattern included")
	}
}

func FuzzFilter(f *testing.F) {
	f.Add("*/*", "acme/secret*", "Acme/Secret-Plans")
	f.Add("acme/[a-c]*", "", "acme/boat")
	f.Add("[", "]", "a/b")
	f.Add("a/\\", "*/?", "a/\\")
	f.Fuzz(func(t *testing.T, include, exclude, name string) {
		filter, err := NewFilter([]string{include}, []string{exclude}, false, false)
		if err != nil {
			return
		}
		got := filter.Match(name, false, false)
		// Each glob on its own, as an include.
		included, err := NewFilter([]string{include}, nil, false, false)
		if err != nil {
			t.Fatalf("include %q was valid with an exclude and is not without", include)
		}
		excluded, err := NewFilter([]string{exclude}, nil, false, false)
		if err != nil {
			t.Fatalf("exclude %q was valid as an exclude and is not as an include", exclude)
		}
		// Exclude wins, and nothing but the include glob includes.
		if want := included.Match(name, false, false) && !excluded.Match(name, false, false); got != want {
			t.Fatalf("Match(%q) with include %q and exclude %q = %v, want %v", name, include, exclude, got, want)
		}
		if filter.Match(name, true, true) != got {
			t.Fatal("the archived and fork flags matter with the switches off")
		}
		strict, err := NewFilter([]string{include}, []string{exclude}, true, true)
		if err != nil || strict.Match(name, true, false) || strict.Match(name, false, true) {
			t.Fatalf("skip switches ignored: %v", err)
		}
		if strict.Match(name, false, false) != got {
			t.Fatal("the switches changed the answer for a plain repository")
		}
	})
}
