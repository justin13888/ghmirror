//go:build unix

package sched

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// startArchive builds what serve builds for issues, pull requests and
// releases.
func (e *env) startArchive(log *slog.Logger) *archive.Archive {
	e.t.Helper()
	var err error
	e.archive, err = archive.New(archive.Options{
		State: e.state, Dir: e.archiveDir(), GitHub: e.client, Kinds: e.set.archive, Room: e.guard.Room,
		Clock: e.clock, Logger: log, Metrics: e.metrics,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return e.archive
}

func (e *env) archiveDir() *archive.Dir { return archive.NewDir(e.layout.Archive, e.layout.Tmp) }

func archiving(s *settings) {
	s.archive = []state.ArchiveKind{state.ArchiveIssue, state.ArchivePull, state.ArchiveRelease}
}

func (e *env) issueTitle(id, number int64) string {
	e.t.Helper()
	item, err := e.state.ArchiveItem(context.Background(), id, state.ArchiveIssue, number)
	if errors.Is(err, state.ErrNotFound) {
		return ""
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return item.Title
}

// The issues of a repository are read after its sync, and nothing about them
// is a failure of the sync.
func TestAcceptance_ArchiveFailureIsolated(t *testing.T) {
	e := newEnv(t, archiving)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	e.gh.SetThread(10, fakegithub.Thread{Number: 1, Title: "It breaks", UpdatedAt: t0.Add(-day)})
	e.gh.Deny(1, "issues")
	e.healthy()
	e.assertMirrored(10, u)
	if e.status(10) != state.StatusOK || !strings.Contains(e.logs.String(), "reading issues, pull requests or releases failed") {
		t.Errorf("status %s\n%s", e.status(10), e.logs.String())
	}
	if n := testutil.ToFloat64(e.metrics.ArchiveSyncs.WithLabelValues("issue", "error")); n != 1 {
		t.Errorf("%v failed reads counted", n)
	}
	// It is due again after an hour, whether or not the App may by then.
	u.Commit("main", "more")
	e.healthy()
	e.assertMirrored(10, u)
	if n := testutil.ToFloat64(e.metrics.ArchiveSyncs.WithLabelValues("issue", "error")); n != 1 {
		t.Errorf("read again within the hour: %v", n)
	}
	e.assertNoTokenAnywhere()
}

func TestAcceptance_ArchiveRetention(t *testing.T) {
	e := newEnv(t, archiving, func(s *settings) { s.retention = 30 * day })
	e.gh.AddInstallation(1, "acme")
	e.add(1, 10, "acme/app")
	e.add(1, 11, "acme/lib")
	issue := fakegithub.Thread{Number: 1, Title: "It breaks", UpdatedAt: t0.Add(-day)}
	e.gh.SetThread(10, issue)
	e.gh.SetThread(11, issue)
	e.healthy()
	if e.issueTitle(10, 1) != "It breaks" {
		t.Fatalf("the issue is not archived\n%s", e.logs.String())
	}
	if n := testutil.ToFloat64(e.metrics.StorageArchive.WithLabelValues("live")); n == 0 {
		t.Error("its size is not in the storage metrics")
	}
	issue.Title, issue.UpdatedAt = "It still breaks", e.clock.Now()
	e.gh.SetThread(10, issue)
	e.clock.Advance(time.Hour)
	e.healthy()
	versions := func() int {
		v, err := e.state.ArchiveVersions(context.Background(), 10, state.ArchiveIssue, 1)
		if err != nil {
			t.Fatal(err)
		}
		return len(v)
	}
	if versions() != 2 || testutil.ToFloat64(e.metrics.StorageArchive.WithLabelValues("retained")) == 0 {
		t.Errorf("%d versions", versions())
	}
	e.clock.Advance(29 * day)
	e.healthy()
	if versions() != 2 {
		t.Error("the old version was removed inside the window")
	}

	// Past the window it goes, and with a repository all that is its own.
	e.clock.Advance(2 * day)
	e.healthy()
	if versions() != 1 || e.issueTitle(10, 1) != "It still breaks" {
		t.Errorf("%d versions after the window", versions())
	}
	e.gh.RemoveRepo(11)
	for e.status(11) != state.StatusOrphaned {
		if res := e.cycle(); !res.Completed {
			t.Fatalf("cycle = %+v", res)
		}
	}
	e.clock.Advance(31 * day)
	e.healthy()
	if e.issueTitle(11, 1) != "" {
		t.Error("the issue of a removed repository is still there")
	}
	if _, err := os.Stat(filepath.Join(e.layout.Archive, "11")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("and so are its files: %v", err)
	}
	if e.issueTitle(10, 1) == "" {
		t.Error("the issue upstream still has was removed")
	}
}

// Below the free-space minimum nothing is stored, and a restart loses nothing.
func TestArchiveDiskGuardAndRestart(t *testing.T) {
	e := newEnv(t, archiving)
	e.gh.AddInstallation(1, "acme")
	e.add(1, 10, "acme/app")
	e.gh.SetThread(10, fakegithub.Thread{Number: 1, Title: "It breaks", UpdatedAt: t0.Add(-day)})
	e.gh.SetRelease(10, fakegithub.Release{ID: 5, Tag: "v1", PublishedAt: t0, Assets: []fakegithub.Asset{
		{ID: 51, Name: "large", Content: make([]byte, 450)}, {ID: 52, Name: "small", Content: make([]byte, 50)},
	}})
	e.healthy()
	assets, err := e.state.ArchiveAssets(context.Background(), 10)
	if err != nil || !assets[51].StoredAt.IsZero() || !strings.Contains(assets[51].LastError, "free space") || assets[52].StoredAt.IsZero() {
		t.Errorf("assets = %+v, %v", assets, err)
	}
	e.free.Store(990)
	e.start()
	e.clock.Advance(time.Hour)
	e.healthy()
	if assets, err = e.state.ArchiveAssets(context.Background(), 10); err != nil || assets[51].StoredAt.IsZero() {
		t.Errorf("with room again: %+v, %v", assets, err)
	}
	if e.issueTitle(10, 1) == "" {
		t.Error("the issue is gone")
	}
}
