//go:build unix

package sched

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

func withLFS(opts lfs.Options) func(*settings) {
	return func(s *settings) { s.lfs = &opts }
}

func (e *env) lfsDir() *lfs.Dir { return lfs.NewDir(filepath.Join(e.layout.Root, "lfs")) }

// startLFS builds what serve builds for LFS, over the same directory.
func (e *env) startLFS(log *slog.Logger) {
	e.t.Helper()
	opts := *e.set.lfs
	dir := e.lfsDir()
	if err := dir.Prepare(); err != nil {
		e.t.Fatal(err)
	}
	opts.State, opts.Mirrors, opts.Storage = e.state, e.mirrors, dir
	opts.Clock, opts.Logger, opts.Metrics, opts.Rand = e.clock, log, e.metrics, func() float64 { return 0 }
	opts.Guard = retention.NewGuard(retention.GuardOptions{
		Path: e.layout.Root, MinFree: config.MinFree{Bytes: 1000}, LFS: true, Logger: log, Metrics: e.metrics,
		Probe: func(string) (uint64, uint64, error) { return e.lfsFree.Load(), 1 << 20, nil },
	})
	var err error
	if e.lfs, err = lfs.New(opts); err != nil {
		e.t.Fatal(err)
	}
	if err := e.lfs.Recover(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

// readLFS reads an object as a reader of a repository would.
func (e *env) readLFS(id int64, oid string) (string, error) {
	e.t.Helper()
	f, err := lfs.NewReader(e.state, e.lfsDir()).Open(context.Background(), id, oid)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	content, err := io.ReadAll(f)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(content), nil
}

func (e *env) assertLFS(id int64, content string) {
	e.t.Helper()
	oid, _ := fakeupstream.Pointer([]byte(content))
	if got, err := e.readLFS(id, oid); err != nil || got != content {
		e.t.Fatalf("object of repository %d = %q, %v; want %q\n%s", id, got, err, content, e.all.String())
	}
}

func (e *env) assertNoLFS(id int64, oid string, want error) {
	e.t.Helper()
	if _, err := e.readLFS(id, oid); !errors.Is(err, want) {
		e.t.Fatalf("object %.8s of repository %d: %v, want %v", oid, id, err, want)
	}
}

func (e *env) missing(id int64, problem state.LFSProblem) int {
	e.t.Helper()
	sum, err := e.state.LFSOfRepo(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return sum.Missing[problem]
}

func (e *env) storedLFS() []string {
	e.t.Helper()
	var oids []string
	if err := e.lfsDir().Each(context.Background(), func(o state.LFSObject) error {
		oids = append(oids, o.OID)
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	slices.Sort(oids)
	return oids
}

// Everything live or archived history points to is fetched, once however
// many repositories point to it, and the credentials go nowhere but to the
// remote.
func TestAcceptance_LFSMirrored(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}))
	e.gh.AddInstallation(1, "acme")
	a, b := e.add(1, 1, "acme/a"), e.add(1, 2, "acme/b")
	a.CommitLFS("main", "old version", []byte("first model"))
	a.CommitLFS("main", "new version", []byte("second model"))
	a.CommitLFS("side", "elsewhere", []byte("on a branch"))
	shared := a.CommitLFS("main", "shared", []byte("shared asset"))
	b.CommitLFS("main", "shared", []byte("shared asset"))
	e.healthy()
	for _, content := range []string{"first model", "second model", "on a branch"} {
		e.assertLFS(1, content)
	}
	e.healthy() // the repository that came second to the shared object
	e.assertLFS(1, "shared asset")
	e.assertLFS(2, "shared asset")
	if n := e.up.LFSDownloads(shared); n != 1 {
		t.Errorf("the shared object was downloaded %d times", n)
	}

	// The next commit is found without reading the history again, and one
	// that is gone upstream before the next poll but archived stays.
	late := a.CommitLFS("side", "late", []byte("late addition"))
	e.healthy()
	e.assertLFS(1, "late addition")
	a.ForcePush("side", "rewritten")
	a.DropLFS(late)
	e.healthy()
	e.assertLFS(1, "late addition")

	batches := e.up.LFSBatches()
	e.healthy()
	if got := e.up.LFSBatches(); got != batches {
		t.Errorf("a cycle with nothing missing asked upstream %d times", got-batches)
	}
	if leaked := e.up.LFSLeaked(); len(leaked) > 0 {
		t.Errorf("downloads carried credentials: %q", leaked)
	}

	// The state DB can be rebuilt: from the mirrors and the directory.
	e.loseState()
	e.healthy()
	e.assertLFS(1, "first model")
	e.assertLFS(1, "late addition")
	if got := e.up.LFSBatches(); got != batches {
		t.Errorf("objects that were there were asked for %d times", got-batches)
	}
	e.assertNoTokenAnywhere()
}

// Off is the default, and off means that upstream's LFS API is never asked.
func TestAcceptance_LFSOptIn(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.add(1, 1, "acme/a").CommitLFS("main", "model", []byte("a model"))
	e.healthy()
	if n := e.up.LFSBatches(); n != 0 {
		t.Errorf("%d batch requests with LFS off", n)
	}
	sum, err := e.state.LFSTotals(context.Background())
	if err != nil || sum.Any() {
		t.Errorf("with LFS off the state DB has %+v, %v", sum, err)
	}
}

// Over a cap or without room on the volume an object waits. Nothing is
// evicted for it, and git goes on.
func TestAcceptance_LFSLimits(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{MaxObject: 100, MaxTotal: 150}))
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 1, "acme/a")
	first := strings.Repeat("a", 80)
	big := u.CommitLFS("main", "too large", []byte(strings.Repeat("b", 101)))
	u.CommitLFS("main", "fits", []byte(first))
	e.healthy()
	e.assertLFS(1, first)
	e.assertNoLFS(1, big, lfs.ErrNotStored)
	if e.missing(1, state.LFSTooLarge) != 1 || e.up.LFSDownloads(big) != 0 {
		t.Errorf("an object over the cap: %d recorded, %d downloads", e.missing(1, state.LFSTooLarge), e.up.LFSDownloads(big))
	}

	late := strings.Repeat("c", 90)
	over := u.CommitLFS("main", "over the budget", []byte(late))
	u.CommitLFS("main", "small", []byte("small"))
	e.healthy()
	e.assertMirrored(1, u)
	e.assertLFS(1, first)
	e.assertLFS(1, "small")
	e.assertNoLFS(1, over, lfs.ErrNotStored)
	if e.missing(1, state.LFSBudget) != 1 {
		t.Error("the object over the budget is not recorded as waiting for it")
	}

	// A larger budget, but no room: 90 bytes would go below min_free.
	e.set.lfs = &lfs.Options{}
	e.start()
	e.lfsFree.Store(1050)
	u.Commit("main", "git goes on")
	e.healthy()
	e.assertMirrored(1, u)
	e.assertNoLFS(1, over, lfs.ErrNotStored)
	if e.missing(1, state.LFSDisk) != 2 {
		t.Errorf("waiting for the disk: %d, want both", e.missing(1, state.LFSDisk))
	}
	e.lfsFree.Store(1 << 20)
	e.healthy()
	e.assertLFS(1, late)
	e.assertLFS(1, strings.Repeat("b", 101))
}

// Whatever goes wrong with LFS, git history is mirrored; the error is
// recorded, and the objects are asked for again.
func TestAcceptance_LFSFailureIsolated(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}))
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 1, "acme/a")
	u.CommitLFS("main", "good", []byte("good"))
	lost := u.CommitLFS("main", "lost", []byte("lost"))
	u.DropLFS(lost)
	bad := u.CommitLFS("main", "damaged", []byte("damaged"))
	e.up.CorruptLFS(bad, []byte("tampere"))
	e.healthy()
	e.assertMirrored(1, u)
	e.assertLFS(1, "good")
	e.assertNoLFS(1, lost, lfs.ErrNotStored)
	e.assertNoLFS(1, bad, lfs.ErrNotStored)
	if e.missing(1, state.LFSError) != 2 || e.status(1) != state.StatusOK {
		t.Fatalf("%d objects failed, repository %s", e.missing(1, state.LFSError), e.status(1))
	}
	u.PutLFS([]byte("lost"))
	e.up.CorruptLFS(bad, nil)
	e.clock.Advance(time.Hour)
	e.healthy()
	e.assertLFS(1, "lost")
	e.assertLFS(1, "damaged")

	// The whole API is down.
	e.up.FailLFS(http.StatusBadGateway)
	u.CommitLFS("main", "during the outage", []byte("during the outage"))
	e.healthy()
	e.assertMirrored(1, u)
	row, err := e.state.LFSRepo(context.Background(), 1)
	if err != nil || !strings.Contains(row.LastError, "HTTP 502") || row.FailCount != 1 {
		t.Fatalf("recorded %+v, %v", row, err)
	}
	before := e.up.LFSBatches()
	if _ = e.s.Cycle(context.Background()); e.up.LFSBatches() != before {
		t.Error("asked again before the delay was over")
	}
	e.up.FailLFS(0)
	e.clock.Advance(time.Hour)
	e.healthy()
	e.assertLFS(1, "during the outage")
	if row, err = e.state.LFSRepo(context.Background(), 1); err != nil || row.LastError != "" || row.FailCount != 0 {
		t.Errorf("after the outage: %+v, %v", row, err)
	}
	e.assertNoTokenAnywhere()
}

// An object goes when retention removes the last history that points to it,
// and not before.
func TestAcceptance_LFSRetention(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}), func(s *settings) { s.retention = 10 * day })
	e.gh.AddInstallation(1, "acme")
	a, b := e.add(1, 1, "acme/a"), e.add(1, 2, "acme/b")
	a.Commit("side", "base")
	b.Commit("side", "base")
	kept := a.CommitLFS("main", "kept", []byte("kept"))
	gone := a.CommitLFS("side", "superseded", []byte("superseded"))
	shared := a.CommitLFS("side", "shared", []byte("shared"))
	b.CommitLFS("main", "shared", []byte("shared"))
	only := b.CommitLFS("main", "only in b", []byte("only in b"))
	e.healthy()
	e.healthy()
	a.ForcePush("side", "rewritten")
	e.healthy()
	e.clock.Advance(9 * day)
	e.healthy()
	e.assertLFS(1, "superseded")

	e.clock.Advance(2 * day)
	e.healthy()
	e.assertNoLFS(1, gone, lfs.ErrNotFound)
	e.assertNoLFS(1, shared, lfs.ErrNotFound) // but the other repository has it
	e.assertLFS(1, "kept")
	e.assertLFS(2, "shared")
	want := []string{kept, shared, only}
	slices.Sort(want)
	if got := e.storedLFS(); !slices.Equal(got, want) {
		t.Fatalf("stored %v, want %v", got, want)
	}

	// The other repository goes away, and with it what only it had.
	e.gh.RemoveRepo(2)
	for range 3 {
		e.cycle()
	}
	e.clock.Advance(9 * day)
	e.healthy()
	e.assertLFS(2, "only in b")
	e.clock.Advance(2 * day)
	e.healthy()
	if got := e.storedLFS(); !slices.Equal(got, []string{kept}) {
		t.Errorf("stored %v, want only %s", got, kept)
	}
}

// A repository that cannot be searched may point to anything, so nothing is
// removed until it can be.
func TestLFSCollectNeedsEveryRepository(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}), func(s *settings) { s.retention = 10 * day })
	e.gh.AddInstallation(1, "acme")
	a := e.add(1, 1, "acme/a")
	e.add(1, 2, "acme/b")
	a.Commit("side", "base")
	gone := a.CommitLFS("side", "superseded", []byte("superseded"))
	e.healthy()
	a.ForcePush("side", "rewritten")
	e.healthy()
	e.clock.Advance(11 * day)
	if _, err := e.mirror(1).ExpireArchive(context.Background(), e.clock.Now().Add(-10*day)); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(e.layout.Repos, "2.git", "refs", "heads", "broken")
	if err := os.WriteFile(broken, []byte(strings.Repeat("1", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := e.lfs.Collect(context.Background()); err == nil || res.Objects != 0 {
		t.Fatalf("Collect = %+v, %v; want an error and nothing removed", res, err)
	}
	if got := e.storedLFS(); !slices.Equal(got, []string{gone}) {
		t.Errorf("stored %v", got)
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if res, err := e.lfs.Collect(context.Background()); err != nil || res.Objects != 1 {
		t.Fatalf("Collect = %+v, %v", res, err)
	}
}
