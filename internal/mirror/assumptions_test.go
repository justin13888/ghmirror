package mirror

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// These tests prove, against real git, the behaviours the design rests on.

// Git refuses to replace `a` with `a/b` in one transaction, which is why the
// apply step deletes and creates in separate batches.
func TestAssumption_DirFileConflictNeedsTwoTransactions(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("df")
	c := u.Commit("a", "one")
	r := e.repo(1)
	e.sync(r, u)

	var one refBatch
	one.delete("refs/heads/a", c)
	one.create("refs/heads/a/b", c)
	if err := r.updateRefs(context.Background(), &one); err == nil {
		t.Fatal("git accepted a -> a/b in one transaction; the three-batch apply would be unnecessary")
	}
	if got := e.live(r).Refs["refs/heads/a"]; got != c {
		t.Fatalf("failed transaction changed refs/heads/a to %q", got)
	}
}

func TestAssumption_DirFileReplacement(t *testing.T) {
	for _, packed := range []bool{false, true} {
		name := "loose"
		if packed {
			name = "packed"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			u := e.up.Create("df")
			u.Commit("main", "base")
			first := u.Commit("a", "one")
			r := e.repo(1)
			e.sync(r, u)
			pack := func() {
				if packed {
					e.mustRun(r, "pack-refs", "--all")
				}
			}

			// a -> a/b
			pack()
			u.DeleteRef("refs/heads/a")
			second := u.Commit("a/b", "two")
			res := e.sync(r, u)
			e.assertMirrors(r, u)
			if !res.Changed || len(res.Changes) != 2 {
				t.Fatalf("changes = %+v", res.Changes)
			}
			e.archiveOf(r, "refs/heads/a", first)

			// a/b -> a
			pack()
			u.DeleteRef("refs/heads/a/b")
			u.SetRef("refs/heads/a", first)
			e.sync(r, u)
			e.assertMirrors(r, u)
			e.archiveOf(r, "refs/heads/a/b", second)

			// and deeper: a -> a/b/c while a/b is archived
			pack()
			u.DeleteRef("refs/heads/a")
			u.SetRef("refs/heads/a/b/c", second)
			e.sync(r, u)
			e.assertMirrors(r, u)
			e.fsck(r)
		})
	}
}

// Staged refs are invisible to clients; archive refs and any retained commit
// are fetchable.
func TestAssumption_IncomingHiddenArchiveFetchable(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("hidden")
	base := u.Commit("main", "base")
	old := u.Commit("topic", "old")
	r := e.repo(1)
	e.sync(r, u)
	u.ForcePush("topic", "rewritten")
	e.sync(r, u)
	archived := e.archiveOf(r, "refs/heads/topic", old)

	staged := e.mustRun(r, "for-each-ref", "--format=%(refname)", "refs/ghmirror/incoming")
	if !strings.Contains(staged, "refs/ghmirror/incoming/heads/main") {
		t.Fatalf("expected staged refs to exist, got %q", staged)
	}
	res, err := e.git.Run(context.Background(), gitx.Cmd{Args: []string{"ls-remote", r.Path()}})
	if err != nil {
		t.Fatal(err)
	}
	advertised := string(res.Stdout)
	if strings.Contains(advertised, "refs/ghmirror/incoming") {
		t.Fatalf("incoming refs are advertised:\n%s", advertised)
	}
	for _, want := range []string{"refs/heads/main", archived.Ref, "refs/ghmirror/log"} {
		if !strings.Contains(advertised, want) {
			t.Fatalf("%s is not advertised:\n%s", want, advertised)
		}
	}

	if err := e.clientFetch(r, "refs/ghmirror/incoming/heads/main:refs/x/main"); err == nil {
		t.Fatal("a client fetched a staged ref by name")
	}
	if err := e.clientFetch(r, archived.Ref+":refs/x/archived"); err != nil {
		t.Fatalf("archive ref is not fetchable: %v", err)
	}
	if err := e.clientFetch(r, old+":refs/x/by-sha"); err != nil {
		t.Fatalf("archived commit is not fetchable by SHA: %v", err)
	}
	if err := e.clientFetch(r, base+":refs/x/base"); err != nil {
		t.Fatalf("reachable commit is not fetchable by SHA: %v", err)
	}
}

func TestInitWritesSpecConfig(t *testing.T) {
	e := newEnv(t)
	r := e.repo(42)
	if got, want := r.Path(), filepath.Join(e.data, "repos", "42.git"); got != want {
		t.Fatalf("path = %s, want %s", got, want)
	}
	// docs/spec/02-data-layout.md, spelled out here so that dropping a setting
	// from the code fails this test. gc.auto=0 and gc.pruneExpire=never in
	// particular are what keeps git from ever deleting an object on its own.
	want := []string{
		"core.bare=true",
		"core.filemode=true",
		"core.fsync=committed,reference",
		"core.logallrefupdates=false",
		"core.repositoryformatversion=0",
		"fetch.unpacklimit=1",
		"gc.auto=0",
		"gc.pruneexpire=never",
		"maintenance.auto=false",
		"uploadpack.allowfilter=true",
		"uploadpack.allowreachablesha1inwant=true",
		"uploadpack.hiderefs=refs/ghmirror/incoming",
	}
	got := strings.Split(e.mustRun(r, "config", "list", "--local"), "\n")
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("repository config =\n %s\nwant\n %s", strings.Join(got, "\n "), strings.Join(want, "\n "))
	}
	if got := e.mustRun(r, "rev-parse", "--is-bare-repository"); got != "true" {
		t.Errorf("is-bare = %q", got)
	}
	if got := e.mustRun(r, "rev-parse", "--show-ref-format"); got != "files" {
		t.Errorf("ref format = %q", got)
	}
	if _, err := os.Stat(r.Path() + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temporary directory still exists: %v", err)
	}
	again, err := e.store.Init(context.Background(), 42)
	if err != nil || again != r {
		t.Fatalf("second Init returned %p, %v; want the same repository", again, err)
	}
}
