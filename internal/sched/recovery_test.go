//go:build unix

package sched

import (
	"context"
	"crypto/rand"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// history is everything a mirror remembers that the state DB does not.
type history struct {
	live     mirror.RefMap
	archives []mirror.ArchiveRef
	snaps    []mirror.Snapshot
}

func (e *env) history(id int64) history {
	e.t.Helper()
	ctx := context.Background()
	m := e.mirror(id)
	var h history
	var err error
	if h.live, err = m.Live(ctx); err != nil {
		e.t.Fatal(err)
	}
	if h.archives, err = m.Archives(ctx); err != nil {
		e.t.Fatal(err)
	}
	if h.snaps, err = m.Snapshots(ctx, 0); err != nil {
		e.t.Fatal(err)
	}
	return h
}

// The state DB is deleted and the scheduler restarted: every repository
// GitHub still lists is re-adopted with its history intact and syncing
// resumes; one GitHub no longer lists is kept and becomes an orphan through
// the usual three listings.
func TestAcceptance_StateLoss(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	app, lib := e.add(1, 10, "acme/app"), e.add(1, 11, "acme/lib")
	e.add(1, 12, "acme/gone")
	e.healthy()
	oldTip := app.Rev("refs/heads/main")
	app.ForcePush("main", "rewritten")
	lib.Tag("v1", lib.Rev("refs/heads/main"))
	e.healthy()
	lib.DeleteRef("refs/tags/v1")
	e.healthy()
	before := map[int64]history{10: e.history(10), 11: e.history(11), 12: e.history(12)}
	if len(before[10].archives) != 1 || before[10].archives[0].OID != oldTip || len(before[11].archives) != 1 {
		t.Fatalf("setup: archives = %+v / %+v", before[10].archives, before[11].archives)
	}

	// The state DB is lost with its WAL files, and one repository leaves
	// GitHub while nobody is looking.
	if err := e.state.Close(); err != nil {
		t.Fatal(err)
	}
	e.state = nil
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(e.layout.StateDB + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	e.gh.RemoveRepo(12)
	e.start()
	if err := e.mirrors.RecoverAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rows, err := e.state.ListRepos(context.Background(), state.ListFilter{}); err != nil || len(rows) != 0 {
		t.Fatalf("the new state DB is not empty: %v, %v", rows, err)
	}

	res := e.healthy()
	if res.Dispatched != 2 || res.OK != 2 {
		t.Fatalf("first cycle on the empty DB = %+v", res)
	}
	for id, name := range map[int64]string{10: "acme/app", 11: "acme/lib"} {
		row := e.row(id)
		if row.Status != state.StatusOK || row.FullName != name || row.SizeBytes == 0 || row.LastSuccessAt.IsZero() {
			t.Errorf("re-adopted repository %d = %+v", id, row)
		}
		if got := e.history(id); !reflect.DeepEqual(got, before[id]) {
			t.Errorf("history of repository %d changed:\n got %+v\nwant %+v", id, got, before[id])
		}
		if resolved, err := e.state.Resolve(context.Background(), name); err != nil || resolved.ID != id {
			t.Errorf("Resolve(%s) = %+v, %v", name, resolved, err)
		}
	}
	// The archived tip is still there to be fetched.
	if _, err := e.gitIn(10, "cat-file", "-e", oldTip+"^{commit}"); err != nil {
		t.Fatalf("the archived tip is gone: %v", err)
	}

	// Syncing resumes, and new history is appended to the old.
	app.Commit("main", "after the loss")
	e.healthy()
	e.assertMirrored(10, app)
	if got := e.history(10); len(got.snaps) != len(before[10].snaps)+1 || len(got.archives) != 1 {
		t.Fatalf("history after resuming: %d snapshots, %d archives", len(got.snaps), len(got.archives))
	}

	// The directory GitHub no longer lists: adopted, never fetched, never
	// deleted, orphaned by the third complete listing.
	if row := e.row(12); row.Status != state.StatusPending || row.MissingCount != 2 || row.InstallationID != 0 {
		t.Fatalf("unlisted directory after two listings = %+v", row)
	}
	hits := e.upstreamHits("acme/gone")
	e.healthy()
	if row := e.row(12); row.Status != state.StatusOrphaned || row.OrphanedAt.IsZero() {
		t.Fatalf("unlisted directory after three listings = %+v", row)
	}
	if !reflect.DeepEqual(e.history(12), before[12]) || e.upstreamHits("acme/gone") != hits {
		t.Fatal("the unlisted repository was changed or fetched")
	}
}

// The scheduled retention pass expires superseded tips past the window,
// reclaims their space and leaves live history alone; repositories orphaned
// or filtered for longer than the window are removed and marked expired.
func TestAcceptance_RetentionPrunes(t *testing.T) {
	const window = 30 * day
	e := newEnv(t, func(s *settings) { s.retention, s.skipArchived = window, true })
	e.gh.AddInstallation(1, "acme")
	app, orphan, filtered := e.add(1, 10, "acme/app"), e.add(1, 11, "acme/orphan"), e.add(1, 12, "acme/filtered")
	payload := make([]byte, 300<<10)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	oldTip := app.CommitContent("topic", "large and about to be discarded", payload)
	e.healthy()
	app.ForcePush("topic", "rewritten")
	e.healthy()
	if _, err := e.gitIn(10, "cat-file", "-e", oldTip); err != nil {
		t.Fatalf("the discarded tip is not archived: %v", err)
	}
	passes := func() float64 { return testutil.ToFloat64(e.metrics.RetentionPasses.WithLabelValues("ok")) }
	if passes() != 1 {
		t.Fatalf("retention passes so far = %v, want the one of the first cycle", passes())
	}

	// One repository leaves GitHub, another becomes filtered.
	e.gh.RemoveRepo(11)
	e.gh.UpdateRepo(12, func(r *fakegithub.Repo) { r.Archived = true })
	for range OrphanAfter {
		e.cycle() // the repository that left is still fetched, in vain, until it is orphaned
	}
	if e.status(11) != state.StatusOrphaned || e.status(12) != state.StatusSkipped || !e.hasDir(11) || !e.hasDir(12) {
		t.Fatalf("statuses = %s / %s", e.status(11), e.status(12))
	}

	// Inside the window, a day later: the daily pass runs and removes
	// nothing.
	e.clock.Advance(day)
	young := app.Rev("refs/heads/topic")
	app.ForcePush("topic", "rewritten again")
	e.healthy()
	if passes() != 2 || len(e.history(10).archives) != 2 || !e.hasDir(11) || !e.hasDir(12) {
		t.Fatalf("after a day: %v passes, %d archives", passes(), len(e.history(10).archives))
	}
	liveBefore := e.history(10).live
	objectsBefore, err := e.gitIn(10, "rev-list", "--objects", "--branches", "--tags")
	if err != nil {
		t.Fatal(err)
	}
	sizeBefore, err := e.mirror(10).Size()
	if err != nil {
		t.Fatal(err)
	}

	// Past the window for the first discard and for the two repositories,
	// not for the second discard.
	e.clock.Advance(window - 12*time.Hour)
	res := e.healthy()
	if passes() != 3 {
		t.Fatalf("no pass ran: %v\n%s", passes(), e.all.String())
	}
	h := e.history(10)
	if len(h.archives) != 1 || h.archives[0].OID != young {
		t.Fatalf("archives after the pass = %+v, want only the young one", h.archives)
	}
	if _, err := e.gitIn(10, "cat-file", "-e", oldTip); err == nil {
		t.Fatal("the expired tip is still in the object store")
	}
	objectsAfter, err := e.gitIn(10, "rev-list", "--objects", "--branches", "--tags")
	if err != nil || objectsAfter != objectsBefore || !reflect.DeepEqual(h.live, liveBefore) {
		t.Fatalf("live history changed: %v", err)
	}
	if _, err := e.gitIn(10, "fsck", "--connectivity-only", "--no-dangling"); err != nil {
		t.Fatalf("fsck: %v", err)
	}
	if after, err := e.mirror(10).Size(); err != nil || after >= sizeBefore-200<<10 {
		t.Fatalf("size went from %d to %d (%v): the 300 KiB tip was not reclaimed", sizeBefore, after, err)
	}
	if testutil.ToFloat64(e.metrics.ArchiveRefsExpired) != 1 || testutil.ToFloat64(e.metrics.ReclaimedBytes) < 200<<10 {
		t.Error("expiry metrics were not recorded")
	}

	// The orphan and the filtered repository are gone, their rows expired;
	// the live repository is untouched and still syncing.
	for _, id := range []int64{11, 12} {
		if e.hasDir(id) || e.status(id) != state.StatusExpired || e.row(id).SizeBytes != 0 {
			t.Errorf("repository %d after the window: dir=%v row=%+v", id, e.hasDir(id), e.row(id))
		}
	}
	if testutil.ToFloat64(e.metrics.RemovedRepos) != 2 || testutil.ToFloat64(e.metrics.RemovedRepoBytes) <= 0 {
		t.Error("removal metrics were not recorded")
	}
	if res.OK != 1 || e.status(10) != state.StatusOK {
		t.Fatalf("cycle of the pass = %+v", res)
	}
	// Still listed and still filtered: it stays expired and is not cloned
	// again. Listed and allowed again: it is mirrored from scratch.
	e.healthy()
	if e.status(12) != state.StatusExpired || e.hasDir(12) {
		t.Fatalf("filtered repository came back: %+v", e.row(12))
	}
	e.gh.UpdateRepo(12, func(r *fakegithub.Repo) { r.Archived = false })
	e.gh.AddRepo(1, fakegithub.Repo{ID: 11, FullName: "acme/orphan"})
	e.healthy()
	e.assertMirrored(11, orphan)
	e.assertMirrored(12, filtered)
}

// The scheduler is stopped in the middle of a fetch. It returns promptly,
// records no failure, and the next cycle (of the same process or of the
// next one) completes the sync with nothing lost.
func TestAcceptance_KillMidSync(t *testing.T) {
	for _, restart := range []bool{true, false} {
		name := map[bool]string{true: "restart", false: "same-process"}[restart]
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.gh.AddInstallation(1, "acme")
			u, other := e.add(1, 10, "acme/app"), e.add(1, 11, "acme/lib")
			u.Commit("topic", "about to be rewritten")
			e.healthy()
			before := e.history(10)
			oldTopic := u.Rev("refs/heads/topic")

			// A pack too large to arrive in one write, stalled part-way.
			big := make([]byte, 1<<20)
			if _, err := rand.Read(big); err != nil {
				t.Fatal(err)
			}
			u.CommitContent("main", "big", big)
			u.ForcePush("topic", "rewritten")
			stalled := e.up.StallFetchAfter(256 << 10)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan CycleResult, 1)
			e.clock.Advance(poll)
			go func() { done <- e.s.Cycle(ctx) }()
			<-stalled
			cancel()
			res := <-done
			if res.Canceled < 1 || res.Failed != 0 || res.Completed {
				t.Fatalf("cancelled cycle = %+v", res)
			}
			e.up.Release()

			// Nothing was lost and nothing is recorded as failing.
			if row := e.row(10); row.Status != state.StatusOK || row.FailCount != 0 || row.LastError != "" {
				t.Fatalf("row after the kill = %+v", row)
			}
			if got := e.history(10); !reflect.DeepEqual(got.live, before.live) {
				t.Fatalf("live refs moved during a cancelled fetch")
			}
			if restart {
				e.start()
				if err := e.mirrors.RecoverAll(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			e.healthy()
			e.assertMirrored(10, u)
			e.assertMirrored(11, other)
			if _, err := e.gitIn(10, "fsck", "--connectivity-only", "--no-dangling"); err != nil {
				t.Fatalf("fsck: %v", err)
			}
			h := e.history(10)
			if len(h.archives) != 1 || h.archives[0].OID != oldTopic || len(h.snaps) != len(before.snaps)+1 {
				t.Fatalf("after recovery: archives %+v, %d snapshots (before %d)", h.archives, len(h.snaps), len(before.snaps))
			}
		})
	}
}
