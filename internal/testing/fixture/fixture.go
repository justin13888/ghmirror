// Package fixture builds what the HTTP-facing packages need in tests: a data
// directory with a state DB and a writable mirror store, fed from a fake
// upstream by the real sync engine.
//
// The test binary must call gitx.AskpassMain from its TestMain: sync hands
// the upstream credentials to git through the askpass helper, which is the
// running binary.
package fixture

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// T0 is where every fixture's fake clock starts.
var T0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// Env is one data directory with its stores and a fake upstream.
type Env struct {
	TB       testing.TB
	Layout   datadir.Layout
	Git      *gitx.Runner
	State    *state.Store
	Mirror   *mirror.Store
	Clock    *clock.Fake
	Upstream *fakeupstream.Server
	Metrics  *obs.Metrics
}

// New prepares an empty environment that is torn down with the test.
func New(tb testing.TB) *Env {
	tb.Helper()
	e := &Env{TB: tb, Clock: clock.NewFake(T0), Upstream: fakeupstream.New(tb), Metrics: obs.NewMetrics()}
	layout, err := datadir.Prepare(tb.TempDir())
	if err != nil {
		tb.Fatal(err)
	}
	e.Layout = layout
	lock, err := layout.Lock()
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = lock.Release() })
	e.Git, err = gitx.New(gitx.Options{
		Home:      layout.Home,
		TmpDir:    layout.Tmp,
		Metrics:   e.Metrics,
		WaitDelay: 2 * time.Second,
		// The askpass helper is the race-instrumented test binary; the race
		// runtime otherwise sleeps a second at every exit.
		ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	e.State, err = state.Open(context.Background(), layout.StateDB)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = e.State.Close() })
	e.Mirror, err = mirror.NewStore(mirror.Options{
		Root: layout.Repos, Git: e.Git, Lock: lock, Clock: e.Clock, Metrics: e.Metrics,
	})
	if err != nil {
		tb.Fatal(err)
	}
	return e
}

// Add registers a repository in the state DB (status pending, nothing
// cloned) and creates its empty upstream.
func (e *Env) Add(id int64, fullName string) *fakeupstream.Repo {
	e.TB.Helper()
	_, _, err := e.State.UpsertRepo(context.Background(),
		state.Discovered{ID: id, InstallationID: 1, FullName: fullName, Private: true},
		state.StatusPending, e.Clock.Now())
	if err != nil {
		e.TB.Fatal(err)
	}
	return e.Upstream.Create(fmt.Sprintf("%d", id))
}

// Sync advances the clock by ten seconds, mirrors the upstream into
// repository id and records the success in the state DB.
func (e *Env) Sync(id int64, u *fakeupstream.Repo) mirror.SyncResult {
	e.TB.Helper()
	ctx := context.Background()
	repo, err := e.Mirror.Init(ctx, id)
	if err != nil {
		e.TB.Fatal(err)
	}
	e.Clock.Advance(10 * time.Second)
	res, err := repo.Sync(ctx, u.URL(), &gitx.Credentials{
		Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword,
	})
	if err != nil {
		e.TB.Fatalf("fixture: sync %d: %v", id, err)
	}
	size, err := repo.Size()
	if err != nil {
		e.TB.Fatal(err)
	}
	if err := e.State.RecordSuccess(ctx, id, e.Clock.Now(), size); err != nil {
		e.TB.Fatal(err)
	}
	return res
}

// Repo opens the mirror of repository id.
func (e *Env) Repo(id int64) *mirror.Repo {
	e.TB.Helper()
	repo, err := e.Mirror.Open(id)
	if err != nil {
		e.TB.Fatal(err)
	}
	return repo
}

// CommitFiles adds a commit to the branch whose tree is exactly files
// (slash-separated path to content) and returns its object ID. Names may
// hold any byte git allows; a name ending in "@" is stored as a symlink to
// its content, without the "@".
func CommitFiles(u *fakeupstream.Repo, branch, msg string, files map[string]string) string {
	tree := writeTree(u, "", files)
	args := []string{"commit-tree", tree, "-m", msg}
	ref := "refs/heads/" + branch
	if tip := u.Rev(ref); tip != "" {
		args = append(args, "-p", tip)
	}
	sha := u.Git(args...)
	u.SetRef(ref, sha)
	return sha
}

// writeTree writes the tree of everything under dir and returns its ID.
func writeTree(u *fakeupstream.Repo, dir string, files map[string]string) string {
	type entry struct{ mode, typ, oid, name string }
	entries := map[string]entry{}
	for name, content := range files {
		rel := name
		if dir != "" {
			var ok bool
			if rel, ok = strings.CutPrefix(name, dir+"/"); !ok {
				continue
			}
		}
		first, _, nested := strings.Cut(rel, "/")
		if _, done := entries[first]; done {
			continue
		}
		if nested {
			entries[first] = entry{"040000", "tree", writeTree(u, path.Join(dir, first), files), first}
			continue
		}
		oid := u.GitInput([]byte(content), "hash-object", "-w", "--stdin")
		if link, ok := strings.CutSuffix(first, "@"); ok {
			entries[first] = entry{"120000", "blob", oid, link}
			continue
		}
		entries[first] = entry{"100644", "blob", oid, first}
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var in strings.Builder
	for _, k := range keys {
		e := entries[k]
		fmt.Fprintf(&in, "%s %s %s\t%s\x00", e.mode, e.typ, e.oid, e.name)
	}
	return u.GitInput([]byte(in.String()), "mktree", "-z")
}
