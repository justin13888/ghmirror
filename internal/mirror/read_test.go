package mirror

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

func TestSnapshotsRecordChanges(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("log")
	r := e.repo(1)
	ctx := context.Background()

	c1 := u.Commit("main", "one")
	t1 := e.sync(r, u)
	c2 := u.Commit("main", "two")
	d1 := u.Commit("dev", "dev")
	e.sync(r, u)
	d2 := u.ForcePush("dev", "dev rewritten")
	u.DeleteRef("refs/heads/main")
	u.SetHead("dev")
	e.sync(r, u)

	snaps, err := r.Snapshots(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 3 || snaps[2].Commit != t1.Snapshot {
		t.Fatalf("snapshots = %+v", snaps)
	}
	ts := e.clock.Now().Unix()
	archive := func(name string) string { return archiveRefName(ts, name) }
	want := [][]Change{
		{
			{Kind: KindForce, Ref: "refs/heads/dev", Old: d1, New: d2, Archive: archive("refs/heads/dev")},
			{Kind: KindDelete, Ref: "refs/heads/main", Old: c2, Archive: archive("refs/heads/main")},
		},
		{
			{Kind: KindCreate, Ref: "refs/heads/dev", New: d1},
			{Kind: KindUpdate, Ref: "refs/heads/main", Old: c1, New: c2},
		},
		{{Kind: KindCreate, Ref: "refs/heads/main", New: c1}},
	}
	for i, s := range snaps {
		if !reflect.DeepEqual(s.Changes, want[i]) {
			t.Errorf("snapshot %d changes =\n %+v\nwant\n %+v", i, s.Changes, want[i])
		}
		if s.Expired {
			t.Errorf("snapshot %d is marked expired", i)
		}
	}
	if !snaps[0].Time.Equal(e.clock.Now()) {
		t.Errorf("newest snapshot time = %v, want %v", snaps[0].Time, e.clock.Now())
	}

	// The commit is what the spec says it is.
	msg := e.mustRun(r, "log", "-1", "--format=%B", logRef)
	wantMsg := "snapshot\n\n" + want[0][0].String() + "\n" + want[0][1].String()
	if msg != wantMsg {
		t.Errorf("snapshot message =\n%s\nwant\n%s", msg, wantMsg)
	}
	if tree := e.mustRun(r, "ls-tree", "--name-only", logRef); tree != "refs" {
		t.Errorf("snapshot tree = %q, want one file named refs", tree)
	}
	blob := e.mustRun(r, "cat-file", "blob", logRef+":refs")
	if want := "HEAD refs/heads/dev\n" + d2 + " refs/heads/dev"; blob != want {
		t.Errorf("refs file =\n%s\nwant\n%s", blob, want)
	}
	if n := e.mustRun(r, "rev-list", "--count", "--min-parents=2", logRef); n != "0" {
		t.Errorf("the log is not linear: %s merge commits", n)
	}

	limited, err := r.Snapshots(ctx, 2)
	if err != nil || len(limited) != 2 || limited[0].Commit != snaps[0].Commit {
		t.Fatalf("Snapshots(limit 2) = %+v, %v", limited, err)
	}
}

// Snapshot dates stay strictly increasing when the clock stands still or
// runs backwards.
func TestSnapshotDatesSurviveClockSteps(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("clock")
	r := e.repo(1)
	ctx := context.Background()
	u.Commit("main", "one")
	e.sync(r, u)
	for range 3 {
		u.ForcePush("main", "again")
		e.clock.Set(t0.Add(-24 * time.Hour)) // before the first snapshot
		if _, err := r.Sync(ctx, u.URL(), e.creds); err != nil {
			t.Fatal(err)
		}
	}
	e.assertLogComplete(r) // includes the ordering check
	archives := e.archives(r)
	if len(archives) != 3 {
		t.Fatalf("archives = %v", archives)
	}
	for i := 1; i < len(archives); i++ {
		if !archives[i].Time.After(archives[i-1].Time) {
			t.Fatalf("archive timestamps are not unique: %v", archives)
		}
	}
	e.assertMirrors(r, u)
}

func TestBundle(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("bundle")
	r := e.repo(1)
	ctx := context.Background()

	c1 := u.Commit("main", "one")
	old := u.Commit("topic", "topic, later rewritten")
	tag := u.AnnotatedTag("v1", c1, "v1")
	e.sync(r, u)
	then := e.clock.Now()
	e.clock.Advance(time.Hour)
	u.ForcePush("topic", "rewritten")
	u.DeleteRef("refs/tags/v1")
	u.Commit("main", "two")
	u.Commit("later", "did not exist then")
	e.sync(r, u)

	refsBefore := e.mustRun(r, "for-each-ref")
	var bundle bytes.Buffer
	if err := r.Bundle(ctx, &bundle, then.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := e.mustRun(r, "for-each-ref"); got != refsBefore {
		t.Fatal("Bundle changed the mirror's refs")
	}
	if left := staleFiles(t, r); len(left) != 0 {
		t.Fatalf("Bundle left files behind: %v", left)
	}

	file := filepath.Join(t.TempDir(), "at.bundle")
	if err := os.WriteFile(file, bundle.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// Git itself accepts it, and a clone has the refs as they were named
	// at that time, with the discarded history.
	clone := filepath.Join(t.TempDir(), "clone.git")
	if _, err := e.git.Run(ctx, gitx.Cmd{Args: []string{"clone", "--quiet", "--mirror", file, clone}}); err != nil {
		t.Fatalf("git clone from the bundle: %v", err)
	}
	in := func(args ...string) string {
		t.Helper()
		res, err := e.git.Run(ctx, gitx.Cmd{Dir: clone, Args: args})
		if err != nil {
			t.Fatalf("git %s in the clone: %v", args[0], err)
		}
		return strings.TrimSpace(string(res.Stdout))
	}
	in("bundle", "verify", "--quiet", file)
	in("fsck", "--strict")
	got := in("for-each-ref", "--format=%(objectname) %(refname)")
	want := strings.Join([]string{c1 + " refs/heads/main", old + " refs/heads/topic", tag + " refs/tags/v1"}, "\n")
	if got != want {
		t.Fatalf("refs in the clone =\n%s\nwant\n%s", got, want)
	}
	if head := in("symbolic-ref", "HEAD"); head != "refs/heads/main" {
		t.Fatalf("HEAD in the clone = %s", head)
	}
	if typ := in("cat-file", "-t", "refs/tags/v1"); typ != "tag" {
		t.Fatalf("v1 in the clone is a %s, want the annotated tag object", typ)
	}

	if err := r.Bundle(ctx, io.Discard, t0.Add(-time.Hour)); !errors.Is(err, ErrBeforeFirstSnapshot) {
		t.Fatalf("Bundle before the first snapshot: %v", err)
	}
}

func TestBundleOfEmptySnapshot(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("emptied")
	r := e.repo(1)
	u.Commit("main", "one")
	e.sync(r, u)
	u.DeleteRef("refs/heads/main")
	e.sync(r, u)
	var out bytes.Buffer
	if err := r.Bundle(context.Background(), &out, e.clock.Now()); !errors.Is(err, ErrEmptySnapshot) {
		t.Fatalf("Bundle of a snapshot without refs: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("Bundle wrote %d bytes before failing", out.Len())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("client went away") }

func TestBundleWriterFailure(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("gone")
	r := e.repo(1)
	u.Commit("main", "one")
	e.sync(r, u)
	if err := r.Bundle(context.Background(), failingWriter{}, e.clock.Now()); err == nil {
		t.Fatal("Bundle ignored a failing writer")
	}
}
