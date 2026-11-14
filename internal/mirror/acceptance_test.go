package mirror

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestAcceptance_ForcePushArchived(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("force")
	u.Commit("main", "one")
	old := u.Commit("main", "two, about to be rewritten away")
	r := e.repo(1)
	e.sync(r, u)

	u.ForcePush("main", "history rewritten")
	res := e.sync(r, u)
	e.assertMirrors(r, u)

	a := e.archiveOf(r, "refs/heads/main", old)
	if !strings.HasPrefix(a.Ref, "refs/ghmirror/archive/") || !strings.HasSuffix(a.Ref, "/heads/main") {
		t.Fatalf("archive ref = %q", a.Ref)
	}
	if !reflect.DeepEqual(res.ArchiveRefs, []string{a.Ref}) {
		t.Fatalf("SyncResult.ArchiveRefs = %v, want [%s]", res.ArchiveRefs, a.Ref)
	}
	// The whole discarded history is there and a client can fetch it,
	// both by the archive ref's name and by the commit's SHA.
	if got := e.mustRun(r, "rev-list", "--count", a.Ref); got != "2" {
		t.Fatalf("archived history has %s commits, want 2", got)
	}
	if err := e.clientFetch(r, a.Ref+":refs/recovered/main"); err != nil {
		t.Fatalf("fetch archive ref: %v", err)
	}
	if err := e.clientFetch(r, old+":refs/recovered/by-sha"); err != nil {
		t.Fatalf("fetch archived commit by SHA: %v", err)
	}
}

func TestAcceptance_DeletionArchived(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("delete")
	u.Commit("main", "one")
	u.Commit("topic", "work")
	tip := u.Commit("topic", "more work, about to be deleted")
	r := e.repo(1)
	e.sync(r, u)

	u.DeleteRef("refs/heads/topic")
	res := e.sync(r, u)
	e.assertMirrors(r, u)
	if _, ok := e.live(r).Refs["refs/heads/topic"]; ok {
		t.Fatal("deleted branch is still live")
	}

	a := e.archiveOf(r, "refs/heads/topic", tip)
	if !reflect.DeepEqual(res.ArchiveRefs, []string{a.Ref}) {
		t.Fatalf("SyncResult.ArchiveRefs = %v, want [%s]", res.ArchiveRefs, a.Ref)
	}
	if err := e.clientFetch(r, a.Ref+":refs/recovered/topic"); err != nil {
		t.Fatalf("fetch archive ref: %v", err)
	}
	if err := e.clientFetch(r, tip+":refs/recovered/by-sha"); err != nil {
		t.Fatalf("fetch archived commit by SHA: %v", err)
	}
}

func TestAcceptance_RefsAt(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("history")
	r := e.repo(1)
	ctx := context.Background()

	type observation struct {
		at   time.Time
		want RefMap
	}
	var seen []observation
	observe := func() {
		t.Helper()
		e.sync(r, u)
		want := RefMap{Refs: maps.Clone(u.Refs())}
		if head := u.Git("symbolic-ref", "HEAD"); want.Refs[head] != "" {
			want.Head = head
		}
		seen = append(seen, observation{e.clock.Now(), want})
		e.clock.Advance(time.Hour)
	}
	c1 := u.Commit("main", "one")
	observe()
	u.Commit("main", "two")
	u.Commit("dev", "dev")
	u.AnnotatedTag("v1", c1, "v1")
	observe()
	u.ForcePush("dev", "dev rewritten")
	u.Tag("v1", c1) // annotated -> lightweight
	observe()
	u.DeleteRef("refs/heads/main")
	u.SetHead("dev")
	observe()
	u.DeleteRef("refs/heads/dev")
	u.DeleteRef("refs/tags/v1")
	observe() // nothing left
	u.Commit("main", "reborn")
	u.SetHead("main")
	observe()

	if _, _, err := r.RefsAt(ctx, seen[0].at.Add(-time.Second)); !errors.Is(err, ErrBeforeFirstSnapshot) {
		t.Fatalf("RefsAt before the first observation: %v", err)
	}
	for i, o := range seen {
		// Exactly at the observation, just before the next one, and any
		// arbitrary moment in between.
		for _, at := range []time.Time{o.at, o.at.Add(17 * time.Minute), o.at.Add(time.Hour - time.Second)} {
			got, snap, err := r.RefsAt(ctx, at)
			if err != nil {
				t.Fatalf("observation %d: RefsAt(%v): %v", i, at, err)
			}
			if !got.Equal(o.want) {
				t.Errorf("observation %d: RefsAt(%v) =\n %v\nwant\n %v", i, at, got, o.want)
			}
			if !snap.Time.Equal(o.at) || snap.Expired {
				t.Errorf("observation %d: snapshot = %+v, want time %v, not expired", i, snap, o.at)
			}
		}
	}
	got, _, err := r.RefsAt(ctx, e.clock.Now().Add(100*365*24*time.Hour))
	if err != nil || !got.Equal(seen[len(seen)-1].want) {
		t.Fatalf("RefsAt(far future) = %v, %v", got, err)
	}
	// Every tip of every past map is still retrievable.
	for i, o := range seen {
		for name, oid := range o.want.Refs {
			if !e.exists(r, oid) {
				t.Errorf("observation %d: tip %s of %s is gone", i, oid, name)
			}
		}
	}
}

func TestAcceptance_MaintenanceKeepsTips(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("maintain")
	r := e.repo(1)
	ctx := context.Background()

	var archived []string
	u.Commit("main", "base")
	for i := range 4 {
		archived = append(archived, u.Commit("topic", "topic work"))
		tag := u.AnnotatedTag("release", u.Rev("refs/heads/topic"), "release")
		archived = append(archived, tag)
		e.sync(r, u)
		// Mix packed and loose storage: maintenance after some rounds,
		// loose snapshot-log objects and fresh packs after others.
		if i%2 == 0 {
			if err := r.Maintain(ctx); err != nil {
				t.Fatal(err)
			}
		}
		u.ForcePush("topic", "topic rewritten")
		u.Commit("main", "main moves on")
		e.sync(r, u)
	}
	u.DeleteRef("refs/heads/topic")
	u.DeleteRef("refs/tags/release")
	e.sync(r, u)

	// Maintenance must not be what decides that an object is garbage: two
	// objects no ref reaches at all have to survive it as well.
	loose, packed := e.unreachable(r, "acceptance")
	objectsBefore := e.mustRun(r, "rev-list", "--objects", "--all")
	for range 3 {
		if err := r.Maintain(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, oid := range []string{loose, packed} {
		if !e.exists(r, oid) {
			t.Errorf("maintenance removed the unreachable object %s: it deletes objects", oid)
		}
	}
	// Every tip that was ever live is reachable only from archive refs now.
	live := e.live(r).Refs
	if len(live) != 1 {
		t.Fatalf("live refs = %v, want only main", live)
	}
	for _, oid := range archived {
		if !e.exists(r, oid) {
			t.Errorf("maintenance removed archived tip %s", oid)
		}
		if _, err := e.run(r, "merge-base", "--is-ancestor", oid+"^{commit}", live["refs/heads/main"]); err == nil {
			t.Errorf("tip %s is reachable from main; the test does not prove anything", oid)
		}
	}
	if after := e.mustRun(r, "rev-list", "--objects", "--all"); after != objectsBefore {
		t.Fatal("the set of reachable objects changed during maintenance")
	}
	e.fsck(r)
	e.assertMirrors(r, u)
	// Maintenance really ran: refs are packed and a multi-pack index exists.
	if got := e.mustRun(r, "count-objects", "-v"); !strings.Contains(got, "count: 0\n") {
		t.Errorf("loose objects remain after maintenance:\n%s", got)
	}
	u.Commit("main", "after maintenance")
	e.sync(r, u)
	e.assertMirrors(r, u)
}

func TestAcceptance_RetentionPrunes(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("retention")
	r := e.repo(1)
	ctx := context.Background()

	u.Commit("main", "base")
	payload := make([]byte, 300<<10)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	oldTip := u.CommitContent("topic", "large and about to be discarded", payload)
	oldTree := u.Git("rev-parse", oldTip+"^{tree}")
	oldTag := u.AnnotatedTag("v0", oldTip, "old tag")
	e.sync(r, u)
	discardedAt := e.clock.Advance(time.Hour)
	u.ForcePush("topic", "rewritten")
	u.DeleteRef("refs/tags/v0")
	e.sync(r, u)
	firstSnapshot := discardedAt.Add(-30 * time.Minute)

	// A second, younger discard that must survive the pass.
	e.clock.Advance(200 * 24 * time.Hour)
	young := u.Rev("refs/heads/topic")
	u.ForcePush("topic", "rewritten again")
	e.sync(r, u)
	if err := r.Maintain(ctx); err != nil { // packs, midx and commit graph in place
		t.Fatal(err)
	}

	liveBefore := e.live(r)
	objectsBefore := e.mustRun(r, "rev-list", "--objects", "--branches", "--tags")
	logBefore := e.mustRun(r, "rev-list", "refs/ghmirror/log")
	sizeBefore, err := r.Size()
	if err != nil {
		t.Fatal(err)
	}

	// 365 days after the first discard, with a 365 day window.
	now := discardedAt.Add(366 * 24 * time.Hour)
	e.clock.Set(now)
	res, err := r.ExpireArchive(ctx, now.Add(-365*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Refs) != 2 {
		t.Fatalf("expired refs = %v, want the old topic tip and the old tag", res.Refs)
	}
	sizeAfter, err := r.Size()
	if err != nil {
		t.Fatal(err)
	}
	if res.ReclaimedBytes < int64(len(payload))*9/10 || sizeBefore-sizeAfter != res.ReclaimedBytes {
		t.Fatalf("reclaimed %d bytes (size %d -> %d), want at least the %d byte payload",
			res.ReclaimedBytes, sizeBefore, sizeAfter, len(payload))
	}
	for _, oid := range []string{oldTip, oldTree, oldTag} {
		if e.exists(r, oid) {
			t.Errorf("object %s survived retention", oid)
		}
	}
	if err := e.clientFetch(r, oldTip+":refs/recovered/expired"); err == nil {
		t.Error("an expired commit is still fetchable")
	}

	// Live history is identical, object for object.
	if got := e.live(r); !got.Equal(liveBefore) {
		t.Fatalf("live refs changed:\n got %v\nwant %v", got, liveBefore)
	}
	if got := e.mustRun(r, "rev-list", "--objects", "--branches", "--tags"); got != objectsBefore {
		t.Fatal("objects reachable from live refs changed")
	}
	if got := e.mustRun(r, "rev-list", "refs/ghmirror/log"); got != logBefore {
		t.Fatal("the snapshot log changed")
	}
	e.fsck(r)
	e.assertMirrors(r, u)

	// The younger discard is inside the window and untouched.
	a := e.archiveOf(r, "refs/heads/topic", young)
	if err := e.clientFetch(r, a.Ref+":refs/recovered/young"); err != nil {
		t.Fatalf("archive ref inside the window is not fetchable: %v", err)
	}

	// The log still lists the old snapshots, marked expired.
	refs, snap, err := r.RefsAt(ctx, firstSnapshot)
	if err != nil || !snap.Expired || refs.Refs["refs/heads/topic"] != oldTip {
		t.Fatalf("RefsAt(expired snapshot) = %v, %+v, %v", refs, snap, err)
	}
	if err := r.Bundle(ctx, io.Discard, firstSnapshot); !errors.Is(err, ErrSnapshotExpired) {
		t.Fatalf("Bundle of an expired snapshot: %v", err)
	}
	snaps, err := r.Snapshots(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var expired []bool
	for _, s := range snaps {
		expired = append(expired, s.Expired)
	}
	if want := []bool{false, false, true}; !reflect.DeepEqual(expired, want) {
		t.Fatalf("snapshot expiry flags (newest first) = %v, want %v", expired, want)
	}

	// Nothing more to do, and the repository keeps working.
	if res, err := r.ExpireArchive(ctx, now.Add(-365*24*time.Hour)); err != nil || len(res.Refs) != 0 || res.ReclaimedBytes != 0 {
		t.Fatalf("second pass = %+v, %v", res, err)
	}
	u.Commit("main", "after retention")
	e.sync(r, u)
	e.assertMirrors(r, u)
	e.fsck(r)
}
