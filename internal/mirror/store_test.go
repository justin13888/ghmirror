package mirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
)

func TestNewStoreValidation(t *testing.T) {
	e := newEnv(t)
	if _, err := NewStore(Options{Root: e.layout.Repos}); err == nil {
		t.Error("NewStore accepted a nil git runner")
	}
	if _, err := NewStore(Options{Root: filepath.Join(e.data, "missing"), Git: e.git}); err == nil {
		t.Error("NewStore accepted a missing root")
	}
	file := filepath.Join(e.data, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(Options{Root: file, Git: e.git}); err == nil {
		t.Error("NewStore accepted a file as root")
	}
	// Defaults: wall clock, discarded logs, private metrics.
	s, err := NewStore(Options{Root: filepath.Join(e.data, "repos"), Git: e.git})
	if err != nil || s.clock == nil || s.log == nil || s.metrics == nil {
		t.Fatalf("NewStore defaults: %+v, %v", s, err)
	}
	// Without the lock it is read-only; with it, writable.
	if !s.ReadOnly() || e.store.ReadOnly() {
		t.Fatalf("ReadOnly: lockless store %v, locked store %v", s.ReadOnly(), e.store.ReadOnly())
	}
	// The lock must be the one of this data directory, and still held.
	other, err := datadir.Prepare(filepath.Join(t.TempDir(), "other"))
	if err != nil {
		t.Fatal(err)
	}
	otherLock, err := other.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(Options{Root: e.layout.Repos, Git: e.git, Lock: otherLock}); err == nil {
		t.Error("NewStore accepted the lock of another data directory")
	}
	if err := otherLock.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(Options{Root: other.Repos, Git: e.git, Lock: otherLock}); err == nil {
		t.Error("NewStore accepted a released lock")
	}
}

func TestStoreOpenAndIDs(t *testing.T) {
	e := newEnv(t)
	for _, id := range []int64{0, -5} {
		if _, err := e.store.Open(id); err == nil || errors.Is(err, ErrNotExist) {
			t.Errorf("Open(%d) = %v, want an invalid-ID error", id, err)
		}
		if _, err := e.store.Init(context.Background(), id); err == nil {
			t.Errorf("Init(%d) succeeded", id)
		}
	}
	if _, err := e.store.Open(3); !errors.Is(err, ErrNotExist) {
		t.Fatalf("Open of a missing repository: %v", err)
	}
	e.repo(30)
	e.repo(4)
	// Things that are not repositories are not listed.
	for _, name := range []string{"notes.git", "07.git", "9.git.tmp", "12"} {
		if err := os.MkdirAll(filepath.Join(e.data, "repos", name), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(e.data, "repos", "5.git"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ids, err := e.store.IDs()
	if err != nil || len(ids) != 2 || ids[0] != 4 || ids[1] != 30 {
		t.Fatalf("IDs = %v, %v", ids, err)
	}
	a, _ := e.store.Open(4)
	b, _ := e.store.Open(4)
	if a != b || a.ID() != 4 {
		t.Fatal("Open returned two different objects for one repository; their mutexes would not exclude")
	}
	// A leftover temporary directory from an interrupted Init is replaced.
	if _, err := e.store.Init(context.Background(), 9); err != nil {
		t.Fatalf("Init over a leftover .git.tmp: %v", err)
	}
}

func TestStoreRemove(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("remove")
	u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	ctx := context.Background()
	if err := e.store.Remove(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.Path()); !os.IsNotExist(err) {
		t.Fatalf("repository directory survives Remove: %v", err)
	}
	if _, err := e.store.Open(1); !errors.Is(err, ErrNotExist) {
		t.Fatalf("Open after Remove: %v", err)
	}
	if err := e.store.Remove(ctx, 1); err != nil {
		t.Fatalf("Remove of a missing repository: %v", err)
	}
	// It can be mirrored afresh.
	r = e.repo(1)
	e.sync(r, u)
	e.assertMirrors(r, u)
}

// Sync, Maintain, ExpireArchive and Recover exclude each other; waiting for
// the mutex honours the context.
func TestRepoMutex(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("mutex")
	u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)

	unlock, err := r.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Sync(ctx, u.URL(), e.creds); !errors.Is(err, context.Canceled) {
		t.Errorf("Sync while locked: %v", err)
	}
	if err := r.Maintain(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Maintain while locked: %v", err)
	}
	if _, err := r.ExpireArchive(ctx, time.Now()); !errors.Is(err, context.Canceled) {
		t.Errorf("ExpireArchive while locked: %v", err)
	}
	if _, err := r.Recover(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Recover while locked: %v", err)
	}
	if err := e.store.Remove(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("Remove while locked: %v", err)
	}
	// Readers are not blocked.
	if _, err := r.Live(context.Background()); err != nil {
		t.Errorf("Live while locked: %v", err)
	}
	if _, err := r.Snapshots(context.Background(), 0); err != nil {
		t.Errorf("Snapshots while locked: %v", err)
	}
	unlock()
	e.sync(r, u)
}

// A kill between deleting archive refs and reclaiming their objects is
// finished by recovery, or by the next retention pass.
func TestExpireArchiveInterrupted(t *testing.T) {
	for _, finish := range []string{"recover", "next-pass"} {
		t.Run(finish, func(t *testing.T) {
			e := newEnv(t)
			u := e.up.Create("expire")
			u.Commit("main", "one")
			old := u.Commit("topic", "old")
			r := e.repo(1)
			e.sync(r, u)
			u.ForcePush("topic", "new")
			e.sync(r, u)
			ctx := context.Background()

			r.hook = func(s Step) error {
				if s == stepExpired {
					return errCrash
				}
				return nil
			}
			res, err := r.ExpireArchive(ctx, e.clock.Now().Add(time.Hour))
			if !errors.Is(err, errCrash) || len(res.Refs) != 1 {
				t.Fatalf("interrupted expiry = %+v, %v", res, err)
			}
			if !e.exists(r, old) || len(e.archives(r)) != 0 {
				t.Fatal("expected the ref gone and the object still present")
			}

			if finish == "recover" {
				r = e.restart(1)
			} else {
				r.hook = nil
				res, err := r.ExpireArchive(ctx, e.clock.Now().Add(time.Hour))
				if err != nil || len(res.Refs) != 0 {
					t.Fatalf("next pass = %+v, %v", res, err)
				}
			}
			if e.exists(r, old) {
				t.Fatal("the expired object was never reclaimed")
			}
			if r.reclaimPending() {
				t.Fatal("the reclaim marker was not cleared")
			}
			e.fsck(r)
			e.assertMirrors(r, u)
		})
	}
}

// Refs that merely look like archive refs are never expired.
func TestExpireArchiveIgnoresForeignRefs(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("foreign")
	c := u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	foreign := []string{
		"refs/ghmirror/archive/notatime/heads/x",
		"refs/ghmirror/archive/007/heads/x",
		"refs/ghmirror/archive/5/other/x",
		"refs/ghmirror/archive/-3/heads/x",
	}
	for _, ref := range foreign {
		e.mustRun(r, "update-ref", ref, c)
	}
	res, err := r.ExpireArchive(context.Background(), e.clock.Now().Add(1000*time.Hour))
	if err != nil || len(res.Refs) != 0 {
		t.Fatalf("ExpireArchive = %+v, %v", res, err)
	}
	if got := e.mustRun(r, "for-each-ref", "--format=%(refname)", "refs/ghmirror/archive"); got != strings.Join(sorted(foreign), "\n") {
		t.Fatalf("foreign refs changed:\n%s", got)
	}
}

func TestMaintainReportsFailure(t *testing.T) {
	e := newEnv(t)
	r := e.repo(1)
	// A repository git cannot work in any more.
	if err := os.RemoveAll(filepath.Join(r.Path(), "objects")); err != nil {
		t.Fatal(err)
	}
	if err := r.Maintain(context.Background()); err == nil {
		t.Fatal("Maintain succeeded on a broken repository")
	}
	var gitErr *gitx.Error
	if _, err := r.Recover(context.Background()); !errors.As(err, &gitErr) {
		t.Fatalf("Recover on a broken repository: %v", err)
	}
	if _, err := r.Live(context.Background()); err == nil {
		t.Fatal("Live succeeded on a broken repository")
	}
}
