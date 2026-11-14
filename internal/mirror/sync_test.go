package mirror

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

func kinds(res SyncResult) map[string]ChangeKind {
	out := map[string]ChangeKind{}
	for _, c := range res.Changes {
		out[c.Ref] = c.Kind
	}
	return out
}

func wantKinds(t *testing.T, res SyncResult, want map[string]ChangeKind) {
	t.Helper()
	if got := kinds(res); !reflect.DeepEqual(got, want) {
		t.Fatalf("changes = %v, want %v", got, want)
	}
	if !res.Changed {
		t.Fatal("Changed = false")
	}
	if res.Snapshot == "" {
		t.Fatal("no snapshot appended for a change")
	}
}

func TestSyncEmptyUpstream(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("empty")
	r := e.repo(1)
	res := e.sync(r, u)
	if res.Changed || res.Snapshot != "" || res.Repoll {
		t.Fatalf("sync of an empty upstream reported %+v", res)
	}
	if !e.live(r).Empty() {
		t.Fatalf("live map = %v", e.live(r))
	}
	if _, _, err := r.RefsAt(context.Background(), e.clock.Now()); !errors.Is(err, ErrBeforeFirstSnapshot) {
		t.Fatalf("RefsAt on an unobserved repository: %v", err)
	}
	snaps, err := r.Snapshots(context.Background(), 0)
	if err != nil || len(snaps) != 0 {
		t.Fatalf("Snapshots = %v, %v", snaps, err)
	}
}

func TestSyncBranchTransitions(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("branches")
	r := e.repo(1)

	c1 := u.Commit("main", "one")
	wantKinds(t, e.sync(r, u), map[string]ChangeKind{"refs/heads/main": KindCreate})
	e.assertMirrors(r, u)

	// Fast-forward: nothing is archived.
	u.Commit("main", "two")
	res := e.sync(r, u)
	wantKinds(t, res, map[string]ChangeKind{"refs/heads/main": KindUpdate})
	if len(res.ArchiveRefs) != 0 || len(e.archives(r)) != 0 {
		t.Fatalf("fast-forward archived something: %v", res.ArchiveRefs)
	}
	e.assertMirrors(r, u)

	// No change: no fetch, no snapshot.
	before := len(e.up.Requests())
	if res := e.sync(r, u); res.Changed || res.Snapshot != "" || len(res.Changes) != 0 {
		t.Fatalf("no-op sync reported %+v", res)
	}
	for _, q := range e.up.Requests()[before:] {
		if q.Command == "fetch" {
			t.Fatal("a no-op sync fetched")
		}
	}

	// Force-push: the old tip is archived.
	c2 := u.Rev("refs/heads/main")
	u.ForcePush("main", "rewritten")
	res = e.sync(r, u)
	wantKinds(t, res, map[string]ChangeKind{"refs/heads/main": KindForce})
	a := e.archiveOf(r, "refs/heads/main", c2)
	if !reflect.DeepEqual(res.ArchiveRefs, []string{a.Ref}) || res.Changes[0].Archive != a.Ref {
		t.Fatalf("archive refs = %v, change = %+v, want %s", res.ArchiveRefs, res.Changes[0], a.Ref)
	}
	if !a.Time.Equal(e.clock.Now()) {
		t.Fatalf("archive time = %v, want %v", a.Time, e.clock.Now())
	}
	e.assertMirrors(r, u)

	// Rewind to an ancestor is also a discard of the newer tip.
	u.SetRef("refs/heads/side", c2)
	e.sync(r, u)
	u.SetRef("refs/heads/side", c1)
	wantKinds(t, e.sync(r, u), map[string]ChangeKind{"refs/heads/side": KindForce})
	e.archiveOf(r, "refs/heads/side", c2)

	// Delete.
	u.DeleteRef("refs/heads/side")
	wantKinds(t, e.sync(r, u), map[string]ChangeKind{"refs/heads/side": KindDelete})
	e.archiveOf(r, "refs/heads/side", c1)
	e.assertMirrors(r, u)
	e.fsck(r)
}

func TestSyncTagTransitions(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("tags")
	r := e.repo(1)
	c1 := u.Commit("main", "one")
	c2 := u.Commit("main", "two")

	u.Tag("light", c1)
	ann1 := u.AnnotatedTag("ann", c1, "first")
	wantKinds(t, e.sync(r, u), map[string]ChangeKind{
		"refs/heads/main": KindCreate, "refs/tags/light": KindCreate, "refs/tags/ann": KindCreate,
	})
	e.assertMirrors(r, u)
	if got := e.live(r).Refs["refs/tags/ann"]; got != ann1 {
		t.Fatalf("annotated tag ref = %s, want the tag object %s", got, ann1)
	}

	// Moving a tag is never a fast-forward, even forwards along history.
	u.Tag("light", c2)
	ann2 := u.AnnotatedTag("ann", c2, "second")
	wantKinds(t, e.sync(r, u), map[string]ChangeKind{"refs/tags/light": KindForce, "refs/tags/ann": KindForce})
	e.archiveOf(r, "refs/tags/light", c1)
	e.archiveOf(r, "refs/tags/ann", ann1)
	e.assertMirrors(r, u)

	u.DeleteRef("refs/tags/light")
	u.DeleteRef("refs/tags/ann")
	wantKinds(t, e.sync(r, u), map[string]ChangeKind{"refs/tags/light": KindDelete, "refs/tags/ann": KindDelete})
	archived := e.archiveOf(r, "refs/tags/ann", ann2)
	e.archiveOf(r, "refs/tags/light", c2)
	e.assertMirrors(r, u)
	if got := e.mustRun(r, "cat-file", "-t", archived.Ref); got != "tag" {
		t.Fatalf("archived annotated tag is a %s", got)
	}
	e.fsck(r)
}

func TestSyncHeadChange(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("head")
	r := e.repo(1)
	u.Commit("main", "one")
	u.Commit("dev", "two")
	e.sync(r, u)
	if got := e.live(r).Head; got != "refs/heads/main" {
		t.Fatalf("HEAD = %q", got)
	}

	u.SetHead("dev")
	res := e.sync(r, u)
	if !res.Changed || len(res.Changes) != 0 || res.Snapshot == "" {
		t.Fatalf("default branch change reported %+v", res)
	}
	if got := e.live(r).Head; got != "refs/heads/dev" {
		t.Fatalf("HEAD = %q after default branch change", got)
	}
	e.assertMirrors(r, u)

	// The old default branch can now be deleted upstream.
	u.DeleteRef("refs/heads/main")
	e.sync(r, u)
	e.assertMirrors(r, u)
}

func TestSyncUpstreamLosesAllRefs(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("lost")
	r := e.repo(1)
	c := u.Commit("main", "one")
	d := u.Commit("dev", "two")
	tag := u.AnnotatedTag("v1", c, "release")
	e.sync(r, u)

	for ref := range u.Refs() {
		u.DeleteRef(ref)
	}
	res := e.sync(r, u)
	wantKinds(t, res, map[string]ChangeKind{
		"refs/heads/main": KindDelete, "refs/heads/dev": KindDelete, "refs/tags/v1": KindDelete,
	})
	if len(e.live(r).Refs) != 0 {
		t.Fatalf("live refs remain: %v", e.live(r).Refs)
	}
	e.archiveOf(r, "refs/heads/main", c)
	e.archiveOf(r, "refs/heads/dev", d)
	e.archiveOf(r, "refs/tags/v1", tag)
	e.assertLogCurrent(r)
	e.fsck(r)

	// And it comes back.
	u.SetRef("refs/heads/main", c)
	e.sync(r, u)
	e.assertMirrors(r, u)
}

// Step 8: upstream moves between the listing and the fetch.
func TestSyncReportsRemoteMovedMidSync(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("race")
	r := e.repo(1)
	u.Commit("main", "one")
	e.sync(r, u)

	u.Commit("main", "two")
	infoRefs := 0
	e.up.OnRequest(func(q fakeupstream.Request) {
		if !q.InfoRefs {
			return
		}
		// The first advertisement belongs to ls-remote, the second to fetch.
		if infoRefs++; infoRefs == 2 {
			u.Commit("main", "three, pushed mid-sync")
			u.Commit("late", "a branch pushed mid-sync")
		}
	})
	res := e.sync(r, u)
	e.up.OnRequest(nil)
	if !res.Repoll {
		t.Fatalf("Repoll = false although upstream moved mid-sync: %+v", res)
	}
	// What was staged is what was applied, so the mirror is already current.
	e.assertMirrors(r, u)
	if res := e.sync(r, u); res.Repoll || res.Changed {
		t.Fatalf("follow-up sync reported %+v", res)
	}
}

func TestSyncRejectsBadRemoteURL(t *testing.T) {
	e := newEnv(t)
	r := e.repo(1)
	for _, bad := range []string{
		"https://user:secret@example.com/x.git",
		"https://token@example.com/x.git",
		"ssh://example.com/x.git",
		"/local/path",
		"ext::sh -c id",
		"--upload-pack=evil",
		"https:///nohost",
		"http://[::1",
	} {
		_, err := r.Sync(context.Background(), bad, e.creds)
		if err == nil {
			t.Errorf("Sync accepted %q", bad)
			continue
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "token@") {
			t.Errorf("error for %q repeats the URL: %v", bad, err)
		}
	}
}

func TestSyncAuthFailure(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("auth")
	u.Commit("main", "one")
	r := e.repo(1)

	wrong := &gitx.Credentials{Username: "x-access-token", Password: "ghs_wrongwrongwrong"}
	_, err := r.Sync(context.Background(), u.URL(), wrong)
	if err == nil || !gitx.IsAuthFailure(err) {
		t.Fatalf("sync with a wrong token: %v", err)
	}
	if strings.Contains(err.Error(), wrong.Password) {
		t.Fatalf("error contains the token: %v", err)
	}
	_, err = r.Sync(context.Background(), u.URL(), nil)
	if err == nil || !gitx.IsAuthFailure(err) {
		t.Fatalf("sync without credentials: %v", err)
	}
	// A failed sync changed nothing, and the next one works.
	if !e.live(r).Empty() {
		t.Fatal("failed sync changed live refs")
	}
	e.sync(r, u)
	e.assertMirrors(r, u)
}
