package mirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// A mirror git no longer recognises must fail, not send git up the tree to
// operate on whatever repository encloses the data directory.
func TestDamagedMirrorNeverTouchesAnEnclosingRepository(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// The data directory lives inside another repository that even has
	// refs shaped like ours.
	if _, err := e.git.Run(ctx, gitx.Cmd{Args: []string{"init", "--quiet", e.data}}); err != nil {
		t.Fatal(err)
	}
	parentDir := filepath.Join(e.data, ".git")
	parent := func(stdin string, args ...string) string {
		t.Helper()
		res, err := e.git.Run(ctx, gitx.Cmd{Dir: parentDir, Args: args, Stdin: strings.NewReader(stdin)})
		if err != nil {
			t.Fatalf("parent: git %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(res.Stdout))
	}
	tree := parent("", "mktree")
	commit := parent("precious\n", "commit-tree", tree)
	for _, ref := range []string{"refs/heads/main", "refs/heads/only-in-parent", "refs/ghmirror/archive/1/heads/x"} {
		parent("", "update-ref", ref, commit)
	}
	parentBefore := parent("", "for-each-ref") + "\n" + parent("", "count-objects", "-v")

	u := e.up.Create("damaged")
	u.Commit("main", "one")
	old := u.Commit("topic", "old")
	r := e.repo(1)
	e.sync(r, u)
	u.ForcePush("topic", "new")
	u.Commit("main", "two")
	e.sync(r, u)

	// Truncate HEAD: the directory is no longer a git repository.
	if err := os.WriteFile(filepath.Join(r.Path(), "HEAD"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	u.Commit("main", "three")
	if _, err := r.Sync(ctx, u.URL(), e.creds); err == nil {
		t.Error("Sync of a damaged mirror succeeded")
	}
	if _, err := r.ExpireArchive(ctx, e.clock.Now().Add(1000*time.Hour)); err == nil {
		t.Error("ExpireArchive of a damaged mirror succeeded")
	}
	if err := r.Maintain(ctx); err == nil {
		t.Error("Maintain of a damaged mirror succeeded")
	}
	if _, err := r.Recover(ctx); err == nil {
		t.Error("Recover of a damaged mirror succeeded")
	}
	if _, err := r.Live(ctx); err == nil {
		t.Error("Live of a damaged mirror succeeded")
	}
	if after := parent("", "for-each-ref") + "\n" + parent("", "count-objects", "-v"); after != parentBefore {
		t.Fatalf("the enclosing repository was changed:\nbefore\n%s\nafter\n%s", parentBefore, after)
	}

	// Repaired, the mirror has lost nothing.
	if err := os.WriteFile(filepath.Join(r.Path(), "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.archiveOf(r, "refs/heads/topic", old)
	e.sync(r, u)
	e.assertMirrors(r, u)
}

// A sync that applied its changes but failed before logging them is logged
// by the next sync before that one moves the refs again.
func TestUnloggedApplyIsLoggedBeforeTheNextChange(t *testing.T) {
	t.Run("intermediate state is recorded", func(t *testing.T) {
		e := newEnv(t)
		u := e.up.Create("unlogged")
		u.Commit("main", "one")
		u.Commit("gone", "gone")
		r := e.repo(1)
		e.sync(r, u)

		u.Commit("main", "two")
		u.DeleteRef("refs/heads/gone")
		e.crashAt(r, u, StepHead) // applied, not logged; no restart follows
		intermediate := u.Refs()

		u.Commit("main", "three")
		u.Commit("late", "late")
		e.sync(r, u)
		e.assertMirrors(r, u)
		e.assertLogComplete(r)

		snaps, refMaps, err := r.snapshots(context.Background(), 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(snaps) != 3 {
			t.Fatalf("got %d snapshots, want 3: the applied-but-unlogged state is missing", len(snaps))
		}
		if got := refMaps[1].Refs; !equalRefs(got, intermediate) {
			t.Fatalf("intermediate snapshot = %v, want %v", got, intermediate)
		}
		at, _, err := r.RefsAt(context.Background(), snaps[1].Time)
		if err != nil || !equalRefs(at.Refs, intermediate) {
			t.Fatalf("RefsAt(intermediate) = %v, %v", at.Refs, err)
		}
	})

	// Fast-forward A->B applied but unlogged, then upstream force-pushes
	// B->C. Logged as one step it would read "force A->C" with no archive
	// ref for A; it must be "update A->B" and then "force B->C <archive>".
	t.Run("fast-forward then force", func(t *testing.T) {
		e := newEnv(t)
		u := e.up.Create("ffforce")
		a := u.Commit("main", "A")
		r := e.repo(1)
		e.sync(r, u)

		b := u.Commit("main", "B")
		e.crashAt(r, u, StepUpdated)
		c := u.ForcePush("main", "C")
		e.sync(r, u)
		e.assertMirrors(r, u)
		e.assertLogComplete(r)

		snaps, err := r.Snapshots(context.Background(), 0)
		if err != nil || len(snaps) != 3 {
			t.Fatalf("snapshots = %d, %v; want 3", len(snaps), err)
		}
		archive := e.archiveOf(r, "refs/heads/main", b)
		wantForce := Change{Kind: KindForce, Ref: "refs/heads/main", Old: b, New: c, Archive: archive.Ref}
		wantUpdate := Change{Kind: KindUpdate, Ref: "refs/heads/main", Old: a, New: b}
		if len(snaps[0].Changes) != 1 || snaps[0].Changes[0] != wantForce {
			t.Errorf("newest snapshot = %+v, want %+v", snaps[0].Changes, wantForce)
		}
		if len(snaps[1].Changes) != 1 || snaps[1].Changes[0] != wantUpdate {
			t.Errorf("middle snapshot = %+v, want %+v", snaps[1].Changes, wantUpdate)
		}
	})
}

func equalRefs(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A handle kept across Remove and a new Init of the same ID is dead: its
// mutex no longer guards the directory.
func TestRemovedHandleIsDead(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("reborn")
	u.Commit("main", "one")
	stale := e.repo(1)
	e.sync(stale, u)
	if err := e.store.Remove(ctx, 1); err != nil {
		t.Fatal(err)
	}
	fresh := e.repo(1)
	if fresh == stale {
		t.Fatal("Init after Remove returned the old handle")
	}

	if _, err := stale.Sync(ctx, u.URL(), e.creds); !errors.Is(err, ErrNotExist) {
		t.Errorf("Sync on a removed handle: %v", err)
	}
	if err := stale.Maintain(ctx); !errors.Is(err, ErrNotExist) {
		t.Errorf("Maintain on a removed handle: %v", err)
	}
	if _, err := stale.ExpireArchive(ctx, e.clock.Now()); !errors.Is(err, ErrNotExist) {
		t.Errorf("ExpireArchive on a removed handle: %v", err)
	}
	if _, err := stale.Recover(ctx); !errors.Is(err, ErrNotExist) {
		t.Errorf("Recover on a removed handle: %v", err)
	}
	if !e.live(fresh).Empty() {
		t.Fatal("the removed handle wrote into the new repository")
	}
	e.sync(fresh, u)
	e.assertMirrors(fresh, u)
}

// The token is for one origin. An upstream that redirects elsewhere gets an
// error, and the other server gets nothing.
func TestCredentialsStayWithTheirOrigin(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	elsewhere := fakeupstream.New(t) // accepts the very same token, if offered
	elsewhere.Create("moved").Commit("main", "bait")
	u := e.up.Create("moved")
	u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	live := e.live(r)

	e.up.RedirectTo(elsewhere.URL)
	e.clock.Advance(time.Minute)
	if _, err := r.Sync(ctx, u.URL(), e.creds); err == nil {
		t.Fatal("Sync followed a redirect to another server")
	}
	if elsewhere.Hits() != 0 {
		t.Errorf("git followed the redirect: %d requests reached the other server", elsewhere.Hits())
	}
	if !e.live(r).Equal(live) {
		t.Error("a redirected sync changed the mirror")
	}

	// Second line of defence, on its own: let git follow the redirect (no
	// http.followRedirects=false) and the askpass helper still refuses the
	// other origin.
	creds := scopedTo(e.creds, u.URL())
	_, err := e.git.Run(ctx, gitx.Cmd{
		Args: []string{"ls-remote", "--end-of-options", u.URL()}, Creds: creds,
	})
	if err == nil {
		t.Fatal("ls-remote through the redirect succeeded")
	}
	if elsewhere.Hits() == 0 {
		t.Fatal("git did not follow the redirect; this half of the test proves nothing")
	}
	if seen := elsewhere.Seen(); len(seen) != 0 {
		t.Fatalf("the other server received credentials: %d", len(seen))
	}

	// Whatever origin a caller writes into the credentials, Sync replaces
	// it with the remote URL's.
	forged := *e.creds
	forged.Origin = elsewhere.URL
	if got := scopedTo(&forged, u.URL()).Origin; got != e.up.URL {
		t.Errorf("scopedTo kept a caller-supplied origin: %q", got)
	}
	if scopedTo(nil, u.URL()) != nil {
		t.Error("scopedTo invented credentials")
	}
	e.up.RedirectTo("")
	e.sync(r, u)
	e.assertMirrors(r, u)
}

// Upstream commands speak http(s) only, whatever URL reaches them.
func TestRemoteCommandsRefuseOtherTransports(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("local")
	u.Commit("main", "one")
	r := e.repo(1)
	fileURL := "file://" + u.Path()

	// Control: the URL works for a git that is not restricted.
	if _, err := e.git.Run(ctx, gitx.Cmd{Args: []string{"ls-remote", fileURL}}); err != nil {
		t.Fatalf("control ls-remote: %v", err)
	}
	if _, err := r.lsRemote(ctx, fileURL, nil); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("ls-remote over file://: %v", err)
	}
	if err := r.fetch(ctx, fileURL, nil); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("fetch over file://: %v", err)
	}
	if err := r.fetch(ctx, "ext::sh -c 'touch "+filepath.Join(e.data, "pwned")+"'", nil); err == nil {
		t.Error("fetch over ext:: succeeded")
	}
	if _, err := os.Stat(filepath.Join(e.data, "pwned")); err == nil {
		t.Fatal("an ext:: transport command ran")
	}
	if len(e.live(r).Refs) != 0 || len(e.mustRun(r, "for-each-ref")) != 0 {
		t.Error("a refused transport still wrote refs")
	}
}

// The retention cut-off is exclusive: an archive ref is expired when its
// timestamp is strictly before the cut-off.
func TestExpireArchiveBoundary(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("boundary")
	old := u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	u.ForcePush("main", "two")
	e.sync(r, u)
	archivedAt := e.archiveOf(r, "refs/heads/main", old).Time

	for _, before := range []time.Time{archivedAt.Add(-time.Second), archivedAt} {
		res, err := r.ExpireArchive(ctx, before)
		if err != nil || len(res.Refs) != 0 || !e.exists(r, old) {
			t.Fatalf("ExpireArchive(%v) with a ref archived at %v = %+v, %v", before, archivedAt, res, err)
		}
	}
	res, err := r.ExpireArchive(ctx, archivedAt.Add(time.Second))
	if err != nil || len(res.Refs) != 1 || e.exists(r, old) {
		t.Fatalf("ExpireArchive one second past the archive time = %+v, %v", res, err)
	}
}
