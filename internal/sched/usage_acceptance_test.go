//go:build unix

package sched

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/state"
)

const kib = 1024

// noise is content that does not compress: it takes its size on disk.
func noise(seed uint64, size int) []byte {
	rnd := rand.New(rand.NewPCG(seed, 1))
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(rnd.Uint32())
	}
	return b
}

func (e *env) usage(id int64) (state.RepoUsage, []state.SnapshotUsage) {
	e.t.Helper()
	ctx := context.Background()
	u, ok, err := e.state.RepoUsage(ctx, id)
	if err != nil || !ok {
		e.t.Fatalf("repository %d is not measured: %v\n%s", id, err, e.logs.String())
	}
	snaps, err := e.state.SnapshotUsages(ctx, id, 0, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return u, snaps
}

func (e *env) wantKiB(what string, got int64, want int64) {
	e.t.Helper()
	// Commits and trees come on top of the files.
	if got < want*kib || got > (want+2)*kib {
		e.t.Errorf("%s: %d bytes, want %d KiB and little more", what, got, want)
	}
}

func (e *env) total() state.UsageSample {
	e.t.Helper()
	history, err := e.state.UsageHistory(context.Background())
	if err != nil || len(history) == 0 {
		e.t.Fatalf("no sample: %v", err)
	}
	return history[len(history)-1]
}

// Repositories with files and LFS objects of known size are measured after
// their syncs: live and retained history, what snapshots share and what one
// holds alone, each LFS object once.
func TestAcceptance_StorageUsage(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}))
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	a, b := e.add(1, 1, "acme/a"), e.add(2, 2, "other/b")
	a.CommitContent("main", "base", noise(1, 200*kib))
	base := a.Rev("main")
	a.CommitLFS("main", "model", noise(10, 40*kib))
	b.CommitLFS("main", "the same model", noise(10, 40*kib))
	e.healthy()

	// Two versions that upstream then rewrites, one after the other.
	for i, size := range []int{100, 30} {
		a.SetRef("refs/heads/work", base)
		a.CommitContent("work", "version", noise(uint64(2+i), size*kib))
		a.CommitLFS("work", "its model", noise(uint64(11+i), size/10*kib))
		e.healthy()
	}
	a.DeleteRef("refs/heads/work")
	e.clock.Advance(usageInterval)
	e.healthy()
	e.clock.Advance(usageInterval) // the shared object has been noticed by now
	e.healthy()

	u, snaps := e.usage(1)
	e.wantKiB("live", u.GitLive, 200)
	e.wantKiB("retained", u.GitRetained, 130)
	if u.LFS != 53*kib || u.LFSRetained != 13*kib || u.LFSShared != 40*kib {
		t.Errorf("LFS objects: %+v", u)
	}
	if u.Snapshots != 4 || len(snaps) != 4 {
		t.Fatalf("%d snapshots, %d measured, want 4", u.Snapshots, len(snaps))
	}
	for i, want := range []struct{ git, own, lfs, lfsOwn int64 }{
		{200, 0, 40, 0}, {230, 30, 43, 3}, {300, 100, 50, 10}, {200, 0, 40, 0},
	} {
		n := snaps[i]
		e.wantKiB(fmt.Sprintf("snapshot %d references", i), n.Git, want.git)
		e.wantKiB(fmt.Sprintf("snapshot %d alone holds", i), n.GitOwn, want.own)
		if n.LFS != want.lfs*kib || n.LFSOwn != want.lfsOwn*kib {
			t.Errorf("snapshot %d: LFS %d, alone %d; want %d KiB, %d KiB", i, n.LFS, n.LFSOwn, want.lfs, want.lfsOwn)
		}
		if n.ArchivedAt.IsZero() != (want.own == 0) {
			t.Errorf("snapshot %d: archived at %v", i, n.ArchivedAt)
		}
	}
	other, _ := e.usage(2)
	if other.LFS != 40*kib || other.LFSShared != 40*kib || other.LFSRetained != 0 {
		t.Errorf("the other repository: %+v", other)
	}
	total := e.total()
	if total.LFS != 53*kib || total.LFSRetained != 13*kib || total.Repos != 2 || total.Git() != u.Git()+other.Git() {
		t.Errorf("total: %+v", total)
	}
	for kind, want := range map[string]int64{"live": total.GitLive, "retained": total.GitRetained, "other": total.GitOther} {
		if got := testutil.ToFloat64(e.metrics.StorageGit.WithLabelValues(kind)); got != float64(want) || want == 0 {
			t.Errorf("metric of %s git bytes = %v, want %d", kind, got, want)
		}
	}
	if got := testutil.ToFloat64(e.metrics.StorageLFS.WithLabelValues("retained")); got != 13*kib {
		t.Errorf("metric of retained LFS bytes = %v", got)
	}
	if got := testutil.ToFloat64(e.metrics.StorageUnmeasured); got != 0 {
		t.Errorf("%v repositories are said to wait", got)
	}
}

// Retention frees what the snapshot that expires said it alone held, and the
// repository is measured again at once.
func TestAcceptance_StorageFreed(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}), func(s *settings) { s.retention = 10 * day })
	e.gh.AddInstallation(1, "acme")
	a := e.add(1, 1, "acme/a")
	base := a.Rev("main")
	version := func(seed uint64, size int) {
		a.SetRef("refs/heads/work", base)
		a.CommitContent("work", "version", noise(seed, size*kib))
		a.CommitLFS("work", "its model", noise(10+seed, size/10*kib))
		e.clock.Advance(2 * day)
		e.healthy()
	}
	version(1, 100)
	version(2, 50)
	version(3, 20)
	before, snaps := e.usage(1)
	if len(snaps) != 3 {
		t.Fatalf("%d snapshots, want 3", len(snaps))
	}
	oldest := snaps[2]
	e.wantKiB("the oldest snapshot alone holds", oldest.GitOwn, 100)
	if oldest.LFSOwn != 10*kib {
		t.Errorf("and %d bytes of LFS objects", oldest.LFSOwn)
	}

	e.clock.Set(oldest.ArchivedAt.Add(10*day + time.Minute))
	e.healthy()
	after, snaps := e.usage(1)
	if !snaps[2].Expired || snaps[1].Expired {
		t.Fatalf("snapshots after the window of the oldest: %+v", snaps)
	}
	if freed := before.GitRetained - after.GitRetained; freed < oldest.GitOwn-kib || freed > oldest.GitOwn+kib {
		t.Errorf("freed %d bytes, the snapshot said %d", freed, oldest.GitOwn)
	}
	if freed := e.total(); freed.LFS != before.LFS-oldest.LFSOwn {
		t.Errorf("LFS objects: %d bytes left of %d, the snapshot said %d would go", freed.LFS, before.LFS, oldest.LFSOwn)
	}
	if after.Git() >= before.Git() {
		t.Errorf("on disk: %d bytes before, %d after", before.Git(), after.Git())
	}
}

// A repository is measured when it changed, not more than once an hour, and
// there is a sample of every day.
func TestUsageIsMeasuredWhenDue(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	a := e.add(1, 1, "acme/a")
	count := func() int {
		return int(testutil.ToFloat64(e.metrics.StorageMeasurements.WithLabelValues("ok")))
	}
	e.healthy()
	e.healthy()
	if n := count(); n != 1 {
		t.Fatalf("measured %d times, want once", n)
	}
	before, _ := e.usage(1)
	a.CommitContent("main", "more", noise(1, 50*kib))
	e.healthy()
	if n := count(); n != 1 {
		t.Errorf("measured again within the hour")
	}
	e.start() // a restart knows no better
	e.healthy()
	if n := count(); n != 1 {
		t.Errorf("measured again within the hour after a restart")
	}
	e.clock.Advance(usageInterval)
	e.healthy()
	after, _ := e.usage(1)
	if n := count(); n != 2 || after.GitLive < before.GitLive+50*kib {
		t.Errorf("after an hour: measured %d times, %+v", n, after)
	}
	for range 3 {
		e.clock.Advance(day)
		e.healthy()
	}
	if n := count(); n != 2 {
		t.Errorf("measured %d times though nothing changed", n)
	}
	history, err := e.state.RepoUsageHistory(context.Background(), 1)
	if err != nil || len(history) != 4 || history[3].GitLive != after.GitLive {
		t.Errorf("samples: %+v, %v", history, err)
	}

	// One that is not synced any more is measured by retention, and one that
	// is removed has no figures.
	if err := e.state.ForgetUsage(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	e.gh.RemoveRepo(1)
	for range 3 {
		e.cycle()
	}
	e.clock.Advance(day)
	e.cycle()
	if u, _ := e.usage(1); u.GitLive != after.GitLive {
		t.Errorf("the orphan: %+v", u)
	}
	e.clock.Advance(366 * day)
	e.cycle()
	if _, ok, err := e.state.RepoUsage(context.Background(), 1); err != nil || ok {
		t.Errorf("after its removal: %v, %v", ok, err)
	}
}

// A repository that cannot be measured does not keep others from it.
func TestUsageFailureIsCounted(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.add(1, 1, "acme/a")
	e.healthy()
	if err := e.state.ForgetUsage(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	// Its live tip points to nothing.
	if err := os.RemoveAll(filepath.Join(e.mirror(1).Path(), "objects", "pack")); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.clock.Advance(day)
	e.cycle()
	if got := testutil.ToFloat64(e.metrics.StorageMeasurements.WithLabelValues("error")); got == 0 {
		t.Errorf("no failure is counted\n%s", e.logs.String())
	}
	if got := testutil.ToFloat64(e.metrics.StorageUnmeasured); got != 1 {
		t.Errorf("%v repositories wait, want 1", got)
	}
}

func TestVolumes(t *testing.T) {
	e := newEnv(t, withLFS(lfs.Options{}))
	dir := t.TempDir()
	e.s.storage = StorageOptions{
		DataDir: dir, LFSDir: dir, MinFree: config.MinFree{Percent: 10}, LFSMinFree: config.MinFree{Bytes: 7},
		LFSMaxTotal: 99, Retention: day,
	}
	e.healthy()
	got, ok, err := e.state.Storage(context.Background())
	if err != nil || !ok || !got.LFS || got.LFSMaxTotal != 99 || got.Retention != day ||
		!slices.Equal(got.Volumes, []state.StorageVolume{{Git: true, LFS: true, Free: 500, Total: 1000, MinFree: 100}}) {
		t.Errorf("on one volume: %+v, %v, %v", got, ok, err)
	}
	e.s.storage.DataDir = "/proc" // another file system
	e.healthy()
	if got, _, err = e.state.Storage(context.Background()); err != nil || len(got.Volumes) != 2 || got.Volumes[0].LFS ||
		!got.Volumes[1].LFS || got.Volumes[1].MinFree != 7 || got.Volumes[1].Total == 0 {
		t.Errorf("on two volumes: %+v, %v", got, err)
	}
	e.s.storage.LFSDir = dir + "/gone"
	e.healthy()
	if got, _, err = e.state.Storage(context.Background()); err != nil || len(got.Volumes) != 1 {
		t.Errorf("with a volume that cannot be measured: %+v, %v", got, err)
	}
}
