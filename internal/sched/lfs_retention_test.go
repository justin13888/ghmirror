//go:build unix

package sched

import (
	"context"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// lfsOff restarts with LFS off.
func (e *env) lfsOff() {
	e.t.Helper()
	e.set.lfs, e.lfs = nil, nil
	e.start()
}

func (e *env) lfsOn() {
	e.t.Helper()
	e.set.lfs = &lfs.Options{}
	e.start()
}

// History that is archived and expires while LFS is off is in no archive ref
// that a search ever saw. Its objects go all the same once LFS is on again.
func TestLFSOfHistoryExpiredWhileOff(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}), func(s *settings) { s.retention = 10 * day })
	e.gh.AddInstallation(1, "acme")
	a := e.add(1, 1, "acme/a")
	a.CommitLFS("main", "kept", []byte("kept"))
	base := a.Rev("main")
	a.SetRef("refs/heads/side", base)
	gone := a.CommitLFS("side", "discarded", []byte("discarded"))
	e.healthy()
	e.assertLFS(1, "discarded")

	e.lfsOff()
	a.DeleteRef("refs/heads/side")
	e.healthy()
	e.clock.Advance(11 * day)
	e.healthy()
	if refs, err := e.mirror(1).Archives(context.Background()); err != nil || len(refs) != 0 {
		t.Fatalf("archived refs before LFS is on again: %v, %v", refs, err)
	}
	if got := e.storedLFS(); len(got) != 2 {
		t.Fatalf("with LFS off retention left %v", got)
	}

	e.lfsOn()
	e.clock.Advance(2 * day)
	e.healthy()
	e.assertNoLFS(1, gone, lfs.ErrNotFound)
	e.assertLFS(1, "kept")
	if got := e.storedLFS(); len(got) != 1 {
		t.Errorf("stored %v, want only the object that is still referenced", got)
	}
}

// storeStray stores an object that nothing references.
func (e *env) storeStray(content string) string {
	e.t.Helper()
	oid, _ := fakeupstream.Pointer([]byte(content))
	staged, err := e.lfsDir().Stage(context.Background(), state.LFSObject{OID: oid, Size: int64(len(content))}, strings.NewReader(content))
	if err != nil {
		e.t.Fatal(err)
	}
	if err := staged.Commit(); err != nil {
		e.t.Fatal(err)
	}
	return oid
}

// With a retention of forever the pass removes nothing, but still finds what
// a repository that is not synced any more references.
func TestLFSRefreshWhenNothingExpires(t *testing.T) {
	e := newEnv(t, func(s *settings) { s.retention = 0 })
	e.gh.AddInstallation(1, "acme")
	a, b := e.add(1, 1, "acme/a"), e.add(1, 2, "acme/b")
	a.CommitLFS("main", "live", []byte("live"))
	shared := b.CommitLFS("main", "shared", []byte("live"))
	lost := b.CommitLFS("main", "only in b", []byte("only in b"))
	e.healthy()
	e.gh.RemoveRepo(2)
	for range 3 {
		e.cycle()
	}
	if got := e.status(2); got != state.StatusOrphaned {
		t.Fatalf("the removed repository is %s", got)
	}

	e.lfsOn()
	stray := e.storeStray("stray")
	e.clock.Advance(2 * day)
	e.healthy()
	e.assertLFS(1, "live")
	if got, err := e.readLFS(2, shared); err != nil || got != "live" {
		t.Errorf("the object both reference, read from the orphan: %q, %v", got, err)
	}
	e.assertNoLFS(2, lost, lfs.ErrNotStored)
	if size, err := e.lfsDir().Size(context.Background(), stray); err != nil || size == 0 {
		t.Errorf("an unreferenced object was removed though nothing expires: %v", err)
	}
}
