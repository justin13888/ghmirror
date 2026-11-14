package mirror

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// crashScenario syncs a repository, then changes upstream in every way the
// apply step handles. It returns the live refs before the change.
func crashScenario(e *env) (*fakeupstream.Repo, *Repo, map[string]string) {
	e.t.Helper()
	u := e.up.Create("crash")
	c1 := u.Commit("main", "one")
	u.Commit("main", "two")
	u.Commit("feature", "feature")
	u.Commit("gone", "gone")
	u.Commit("a", "a")
	u.AnnotatedTag("v1", c1, "v1")
	u.Tag("v2", c1)
	u.Tag("v3", c1)
	r := e.repo(1)
	e.sync(r, u)
	prev := maps.Clone(e.live(r).Refs)

	c3 := u.Commit("main", "three")           // fast-forward
	u.ForcePush("feature", "feature, redone") // force
	u.DeleteRef("refs/heads/gone")            // delete
	u.DeleteRef("refs/heads/a")               // a -> a/b
	u.Commit("a/b", "a/b")
	u.AnnotatedTag("v1", c3, "v1 moved") // tag move
	u.DeleteRef("refs/tags/v2")          // tag delete
	u.Tag("v3", c3)                      // lightweight tag moved forwards along history
	u.Commit("new", "new")               // create
	u.SetHead("new")                     // default branch change
	return u, r, prev
}

// restart simulates the process coming back: a fresh store, then the
// startup recovery pass.
func (e *env) restart(id int64) *Repo {
	e.t.Helper()
	e.reopen()
	if err := e.store.RecoverAll(context.Background()); err != nil {
		e.t.Fatalf("RecoverAll: %v", err)
	}
	r, err := e.store.Open(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// assertNothingLost checks the invariants a kill must never break.
func (e *env) assertNothingLost(r *Repo, prev map[string]string) {
	e.t.Helper()
	live := e.live(r).Refs
	archives := e.archives(r)
	type key struct{ name, oid string }
	seen := map[key]string{}
	for _, a := range archives {
		k := key{a.Name, a.OID}
		if other, dup := seen[k]; dup {
			e.t.Errorf("duplicate archive refs for %s@%s: %s and %s", a.Name, a.OID, other, a.Ref)
		}
		seen[k] = a.Ref
	}
	for name, oid := range prev {
		if !e.exists(r, oid) {
			e.t.Errorf("previously live tip %s of %s is gone", oid, name)
		}
		if live[name] == oid || seen[key{name, oid}] != "" {
			continue
		}
		// Not live and not archived: only acceptable when a branch was
		// fast-forwarded, so the tip is still part of live history. A tag
		// has no such excuse: any change of a tag must archive the old one,
		// even a move forwards along history.
		if cur, ok := live[name]; ok && strings.HasPrefix(name, headsPrefix) {
			if _, err := e.run(r, "merge-base", "--is-ancestor", oid, cur); err == nil {
				continue
			}
		}
		e.t.Errorf("previously live tip %s of %s is neither live nor archived", oid, name)
	}
	e.fsck(r)
}

// assertLogComplete checks that every discarded tip in the snapshot log
// names an archive ref that exists and holds that tip.
func (e *env) assertLogComplete(r *Repo) {
	e.t.Helper()
	snaps, err := r.Snapshots(context.Background(), 0)
	if err != nil {
		e.t.Fatal(err)
	}
	for i, s := range snaps {
		if i+1 < len(snaps) && !s.Time.After(snaps[i+1].Time) {
			e.t.Errorf("snapshot dates not strictly increasing: %v then %v", snaps[i+1].Time, s.Time)
		}
		for _, c := range s.Changes {
			if !c.needsArchive() {
				continue
			}
			if c.Archive == "" {
				e.t.Errorf("snapshot %s: %s of %s has no archive ref", s.Commit, c.Kind, c.Ref)
				continue
			}
			if got := e.mustRun(r, "rev-parse", c.Archive); got != c.Old {
				e.t.Errorf("snapshot %s: %s points at %s, want %s", s.Commit, c.Archive, got, c.Old)
			}
		}
	}
}

func TestAcceptance_KillMidSync(t *testing.T) {
	for _, step := range []Step{StepListed, StepFetched, StepArchived, StepDeleted, StepUpdated, StepHead, StepLogged} {
		t.Run(string(step), func(t *testing.T) {
			e := newEnv(t)
			u, r, prev := crashScenario(e)
			e.crashAt(r, u, step)
			e.assertNothingLost(r, prev)

			r = e.restart(1)
			e.assertNothingLost(r, prev)
			e.assertLogCurrent(r) // recovery logged whatever had been applied
			e.sync(r, u)
			e.assertMirrors(r, u)
			e.assertNothingLost(r, prev)
			e.assertLogComplete(r)
		})
	}

	// A kill part-way through the update batch: some live refs moved, the
	// rest did not.
	t.Run("mid-update", func(t *testing.T) {
		e := newEnv(t)
		u, r, prev := crashScenario(e)
		e.crashAt(r, u, StepDeleted)
		e.mustRun(r, "update-ref", "refs/heads/main", u.Rev("refs/heads/main"), prev["refs/heads/main"])
		e.mustRun(r, "update-ref", "refs/heads/a/b", u.Rev("refs/heads/a/b"))
		e.mustRun(r, "update-ref", "refs/tags/v1", u.Rev("refs/tags/v1"), prev["refs/tags/v1"])
		e.mustRun(r, "update-ref", "refs/tags/v3", u.Rev("refs/tags/v3"), prev["refs/tags/v3"])

		r = e.restart(1)
		e.assertNothingLost(r, prev)
		e.assertLogCurrent(r)
		e.sync(r, u)
		e.assertMirrors(r, u)
		e.assertNothingLost(r, prev)
		e.assertLogComplete(r)
	})

	// Killed again and again at the same and at later steps.
	t.Run("repeated", func(t *testing.T) {
		e := newEnv(t)
		u, r, prev := crashScenario(e)
		for _, step := range []Step{StepArchived, StepArchived, StepDeleted, StepDeleted, StepUpdated, StepHead} {
			e.crashAt(r, u, step)
			r = e.restart(1)
			e.assertNothingLost(r, prev)
		}
		e.sync(r, u)
		e.assertMirrors(r, u)
		e.assertNothingLost(r, prev)
		e.assertLogComplete(r)
	})

	// Upstream changes again between the kill and the recovery.
	t.Run("upstream-moves-on", func(t *testing.T) {
		e := newEnv(t)
		u, r, prev := crashScenario(e)
		e.crashAt(r, u, StepDeleted)
		u.ForcePush("main", "main rewritten after the crash")
		u.DeleteRef("refs/heads/a/b")
		u.Commit("a", "a is back")
		r = e.restart(1)
		e.sync(r, u)
		e.assertMirrors(r, u)
		e.assertNothingLost(r, prev)
		e.assertLogComplete(r)
	})

	// Real kills of real git processes.
	t.Run("mid-fetch", func(t *testing.T) { killMidFetch(t, sigkill, true) })
	t.Run("mid-fetch-no-restart", func(t *testing.T) { killMidFetch(t, sigkill, false) })
	t.Run("mid-fetch-cancelled", func(t *testing.T) { killMidFetch(t, cancelled, false) })
	t.Run("stale-ref-lock", killInsideRefTransaction)
}

// An archive ref left by an interrupted apply is replaced, not reused, when
// the tip is finally discarded: retention must count from the moment the
// tip stopped being live, not from the crash.
func TestPendingArchiveIsSuperseded(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("pending")
	a := u.Commit("x", "A")
	r := e.repo(1)
	e.sync(r, u)

	u.ForcePush("x", "B")
	e.crashAt(r, u, StepArchived)
	crashTime := e.clock.Now()
	if got := e.archiveOf(r, "refs/heads/x", a); !got.Time.Equal(crashTime) {
		t.Fatalf("pending archive time = %v", got.Time)
	}
	// Upstream reverts before we recover: A is live again and stays live.
	u.SetRef("refs/heads/x", a)
	r = e.restart(1)
	if res := e.sync(r, u); res.Changed {
		t.Fatalf("sync after revert changed something: %+v", res)
	}

	e.clock.Advance(1000 * time.Hour)
	u.ForcePush("x", "C")
	e.sync(r, u)
	got := e.archiveOf(r, "refs/heads/x", a) // exactly one
	if !got.Time.Equal(e.clock.Now()) {
		t.Fatalf("archive time = %v, want the time A was really discarded (%v), not the crash (%v)",
			got.Time, e.clock.Now(), crashTime)
	}
	e.assertLogComplete(r)
}

// A logged archive ref is history and stays, even when the same tip is
// discarded from the same ref a second time.
func TestLoggedArchiveIsKept(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("twice")
	a := u.Commit("x", "A")
	r := e.repo(1)
	e.sync(r, u)
	b := u.ForcePush("x", "B")
	e.sync(r, u)
	u.SetRef("refs/heads/x", a)
	e.sync(r, u)
	u.ForcePush("x", "C")
	e.sync(r, u)

	count := 0
	for _, ar := range e.archives(r) {
		if ar.Name == "refs/heads/x" && ar.OID == a {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("archive refs for A = %d, want 2 (one per time it was discarded)", count)
	}
	e.archiveOf(r, "refs/heads/x", b)
	e.assertLogComplete(r)
}
