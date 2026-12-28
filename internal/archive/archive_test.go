package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

func TestNewNeedsItsParts(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New without options succeeded")
	}
}

func TestAcceptance_ArchiveOptIn(t *testing.T) {
	e := newEnv(t)
	e.fill()
	due, err := e.a.Due(ctx, 1)
	if err != nil || due {
		t.Errorf("with every kind off something is due: %v", err)
	}
	e.must(e.sync(0))
	if calls := e.gh.Calls(); len(calls) != 0 {
		t.Errorf("GitHub was asked: %v", calls)
	}
	if got := e.files(); len(got) != 0 {
		t.Errorf("files: %v", got)
	}
}

func TestAcceptance_ArchiveMirrored(t *testing.T) {
	e := newEnv(t, every...)
	issue, pull, release := e.fill()
	e.must(e.sync(0))

	if d := e.version(state.ArchiveIssue, 1, 1).Thread; d.Title != "It breaks" || d.Body != "Steps" || d.State != "open" || d.Author != "ada" ||
		len(d.Labels) != 1 || d.Labels[0].Name != "bug" || len(d.Comments) != 1 || d.Comments[0].Body != "Me too" || d.Pull != nil {
		t.Errorf("issue = %+v", d)
	}
	if d := e.version(state.ArchivePull, 2, 1).Thread; d.State != "merged" || d.Pull == nil || d.Pull.MergedBy != "bob" || d.Pull.Head.Label != "acme:work" ||
		len(d.Reviews) != 1 || d.Reviews[0].State != "APPROVED" || len(d.ReviewComments) != 1 || d.ReviewComments[0].Path != "main.go" || len(d.Comments) != 1 {
		t.Errorf("pull request = %+v", d)
	}
	if d := e.version(state.ArchiveRelease, 5, 1).Release; d.Tag != "v1" || d.Body != "Notes" || len(d.Assets) != 2 {
		t.Errorf("release = %+v", d)
	}
	if e.content(51) != "zipped" || e.content(52) != "sums" {
		t.Error("the assets are not stored")
	}
	if _, err := e.State.ArchiveItem(ctx, 1, state.ArchiveIssue, 2); !errors.Is(err, state.ErrNotFound) {
		t.Errorf("the pull request is an issue too: %v", err)
	}

	// Nothing is read again within the hour, and nothing unchanged is stored
	// or downloaded again, by a partial read or by a full one.
	e.gh.ResetCalls()
	e.must(e.sync(30 * time.Minute))
	if n := len(e.gh.Calls()); n != 0 {
		t.Errorf("%d requests within the hour", n)
	}
	e.must(e.sync(time.Hour))
	e.must(e.sync(25 * time.Hour))
	for _, endpoint := range []string{fakegithub.Issue, fakegithub.Pull, fakegithub.AssetContent} {
		if n := e.gh.Count(endpoint); n != 0 {
			t.Errorf("%s: %d requests although nothing changed", endpoint, n)
		}
	}

	// An edited comment does not move its issue. A label moves it.
	issue.Comments[0] = said(11, "Me too, on Linux", e.Clock.Now())
	e.gh.SetThread(1, issue)
	pull.ReviewComments[0].Body, pull.ReviewComments[0].At = "Why not?", e.Clock.Now()
	e.gh.SetThread(1, pull)
	release.Body = "Better notes"
	release.Assets[1] = fakegithub.Asset{ID: 53, Name: "sums.txt", Content: []byte("new sums")}
	e.gh.SetRelease(1, release)
	e.must(e.sync(time.Hour))
	if d := e.version(state.ArchiveIssue, 1, 2).Thread; d.Comments[0].Body != "Me too, on Linux" {
		t.Errorf("comment = %+v", d.Comments[0])
	}
	if d := e.version(state.ArchivePull, 2, 2).Thread; d.ReviewComments[0].Body != "Why not?" {
		t.Errorf("comment on the diff = %+v", d.ReviewComments[0])
	}
	if d := e.version(state.ArchiveRelease, 5, 2).Release; d.Body != "Better notes" || e.content(53) != "new sums" {
		t.Errorf("release = %+v", d)
	}
	if a := e.assets(); a[52].GoneAt.IsZero() || !a[51].GoneAt.IsZero() || !a[53].GoneAt.IsZero() {
		t.Errorf("assets = %+v", a)
	}
	issue.Labels, issue.UpdatedAt = nil, e.Clock.Now()
	e.gh.SetThread(1, issue)
	e.must(e.sync(time.Hour))
	e.version(state.ArchiveIssue, 1, 3)

	// Deletions leave no trace but in a full read.
	issue.Comments = nil
	e.gh.SetThread(1, issue)
	e.gh.DeleteRelease(1, 5)
	e.must(e.sync(25 * time.Hour))
	e.version(state.ArchiveIssue, 1, 4)
	e.gh.DeleteThread(1, 1)
	e.must(e.sync(25 * time.Hour))
	if e.item(state.ArchiveIssue, 1).DeletedAt.IsZero() || e.item(state.ArchiveRelease, 5).DeletedAt.IsZero() {
		t.Error("a deletion was not noticed")
	}
	if !e.item(state.ArchivePull, 2).DeletedAt.IsZero() {
		t.Error("a pull request that is still there counts as deleted")
	}
	e.version(state.ArchiveIssue, 1, 4) // still readable

	// It may come back.
	e.gh.SetThread(1, issue)
	e.must(e.sync(25 * time.Hour))
	if !e.item(state.ArchiveIssue, 1).DeletedAt.IsZero() {
		t.Error("an issue that is there again counts as deleted")
	}
	for _, secret := range append(e.gh.Tokens(), fakegithub.AssetSignature) {
		if strings.Contains(e.logs.String(), secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
}

func TestAcceptance_ArchiveRetention(t *testing.T) {
	const window = 30 * 24 * time.Hour
	e := newEnv(t, every...)
	issue, _, release := e.fill()
	e.must(e.sync(0))
	expire := func() Removed {
		t.Helper()
		out, err := e.a.Expire(ctx, e.Clock.Now().Add(-window))
		e.must(err)
		return out
	}
	issue.Body, issue.UpdatedAt = "Edited", e.Clock.Now()
	e.gh.SetThread(1, issue)
	release.Assets = release.Assets[:1]
	e.gh.SetRelease(1, release)
	e.must(e.sync(time.Hour))
	// Kept exactly as long as the window.
	e.Clock.Advance(window)
	if got := expire(); got.Items != 0 {
		t.Fatalf("removed inside the window: %+v", got)
	}
	e.Clock.Advance(time.Second)
	// The first versions of the issue and the release, and the asset.
	if got := expire(); got.Items != 3 || got.Bytes == 0 {
		t.Fatalf("removed: %+v", got)
	}
	if _, err := e.dir.Read(1, state.ArchiveIssue, 1, 1); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the replaced version is still there: %v", err)
	}
	if e.content(52) != "" || e.content(51) != "zipped" {
		t.Error("the wrong asset was removed")
	}
	e.version(state.ArchiveIssue, 1, 2)
	if got := expire(); got.Items != 0 {
		t.Errorf("a second pass removed %+v", got)
	}

	e.gh.DeleteThread(1, 1)
	e.must(e.sync(25 * time.Hour))
	e.Clock.Advance(window + time.Second)
	if got := expire(); got.Items != 1 {
		t.Errorf("deleted issue: %+v", got)
	}
	if _, err := e.State.ArchiveItem(ctx, 1, state.ArchiveIssue, 1); !errors.Is(err, state.ErrNotFound) {
		t.Errorf("the deleted issue is still known: %v", err)
	}
	if got := e.files(); slices.ContainsFunc(got, func(f string) bool { return strings.Contains(f, "/issue/") }) {
		t.Errorf("files: %v", got)
	}

	e.must(e.a.Remove(ctx, 1))
	if got := e.files(); len(got) != 0 || len(e.assets()) != 0 || !e.syncOf(state.ArchivePull).SyncedAt.IsZero() {
		t.Errorf("left of a removed repository: %v", got)
	}
}

func TestAcceptance_ArchiveFailureIsolated(t *testing.T) {
	e := newEnv(t, every...)
	_, _, release := e.fill()
	e.gh.SetThread(1, fakegithub.Thread{Number: 3, Title: "Another", UpdatedAt: long.Add(-time.Hour)})
	release.Assets[0].Corrupt = true
	e.gh.SetRelease(1, release)
	e.gh.Deny(1, "pull_requests")
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Issue, Status: 500})
	err := e.sync(0)
	if err == nil {
		t.Fatal("no error")
	}
	if s := e.syncOf(state.ArchivePull); !strings.Contains(s.LastError, `permission "Pull requests"`) || !s.SyncedAt.IsZero() {
		t.Errorf("pull requests: %+v", s)
	}
	if s := e.syncOf(state.ArchiveIssue); !strings.Contains(s.LastError, "HTTP 500") || !s.SyncedAt.IsZero() {
		t.Errorf("issues: %+v", s)
	}
	if a := e.assets()[51]; !a.StoredAt.IsZero() || !strings.Contains(a.LastError, "SHA-256") || e.content(51) != "" {
		t.Errorf("damaged asset: %+v", a)
	}
	if e.content(52) != "sums" {
		t.Error("a damaged asset kept another from being stored")
	}
	if got := e.files(); slices.ContainsFunc(got, func(f string) bool { return strings.Contains(f, "tmp/") }) {
		t.Errorf("left behind: %v", got)
	}

	// All of it is made up for.
	e.gh.ClearFaults()
	release.Assets[0].Corrupt = false
	e.gh.SetRelease(1, release)
	if err := e.sync(time.Hour); err == nil {
		t.Error("the missing permission is not reported any more")
	}
	e.version(state.ArchiveIssue, 1, 1)
	e.version(state.ArchiveIssue, 3, 1)
	if s := e.syncOf(state.ArchiveIssue); s.LastError != "" || s.SyncedAt.IsZero() {
		t.Errorf("issues: %+v", s)
	}
	if a := e.assets()[51]; a.StoredAt.IsZero() || a.LastError != "" || e.content(51) != "zipped" {
		t.Errorf("asset: %+v", a)
	}

	// An outage deletes nothing, nor does a repository without issues.
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Issues, Status: 502})
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Releases, Status: 502})
	if err := e.sync(25 * time.Hour); err == nil {
		t.Error("an outage is not reported")
	}
	e.gh.ClearFaults()
	e.gh.DisableIssues(1)
	_ = e.sync(25 * time.Hour) // the permission
	if s := e.syncOf(state.ArchiveIssue); s.LastError != "" {
		t.Errorf("issues turned off: %+v", s)
	}
	if !e.item(state.ArchiveIssue, 1).DeletedAt.IsZero() || !e.item(state.ArchiveRelease, 5).DeletedAt.IsZero() {
		t.Error("something counts as deleted")
	}
}

// Many failures end a read; one item that cannot be fetched does not.
func TestManyFailures(t *testing.T) {
	e := newEnv(t, state.ArchiveIssue)
	for n := range int64(15) {
		e.gh.SetThread(1, fakegithub.Thread{Number: n + 1, Title: fmt.Sprint(n), UpdatedAt: long})
	}
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Issue, Status: 404, Times: -1})
	e.must(e.sync(0)) // gone between the listing and the request
	e.gh.ClearFaults()
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.IssueComments, Status: 422, Times: -1})
	e.gh.ResetCalls()
	if err := e.sync(25 * time.Hour); err == nil || !strings.Contains(err.Error(), "given up after 10") {
		t.Errorf("error = %v", err)
	}
	if n := e.gh.Count(fakegithub.Issue); n != maxFailures {
		t.Errorf("%d issues were asked for", n)
	}
}

// While little of the quota is left the archive waits, and it goes on without
// fetching again what it has.
func TestSyncLeavesQuotaToDiscovery(t *testing.T) {
	e := newEnv(t, state.ArchiveIssue)
	e.fill()
	e.gh.SetQuota(900, 5000, e.Clock.Now().Add(30*time.Minute))
	var limited *github.RateLimitError
	if err := e.sync(0); !errors.As(err, &limited) {
		t.Fatalf("error = %v", err)
	}
	if s := e.syncOf(state.ArchiveIssue); !s.AttemptedAt.IsZero() {
		t.Errorf("waiting counts as an attempt: %+v", s)
	}
	e.gh.ResetCalls()
	if err := e.sync(time.Minute); !errors.As(err, &limited) || len(e.gh.Calls()) != 0 {
		t.Errorf("before the reset: %v, %v", err, e.gh.Calls())
	}
	e.gh.SetQuota(5000, 5000, e.Clock.Now().Add(time.Hour))
	e.must(e.sync(30 * time.Minute))
	e.version(state.ArchiveIssue, 1, 1)
}

func TestSyncStopsWithoutRoom(t *testing.T) {
	e := newEnv(t, every...)
	e.fill()
	e.full.Store(true)
	if err := e.sync(0); !errors.Is(err, ErrNoRoom) {
		t.Errorf("error = %v", err)
	}
	if got := e.files(); len(got) != 0 {
		t.Errorf("files: %v", got)
	}
	e.full.Store(false)
	e.must(e.sync(time.Hour))
	e.version(state.ArchiveIssue, 1, 1)
}

func TestSyncCanceled(t *testing.T) {
	e := newEnv(t, every...)
	e.fill()
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := e.a.Sync(ctx, 1, github.RepoRef{Installation: 1, FullName: "acme/app"}); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v", err)
	}
}

// Without the state DB the files are all there is: the next read indexes them
// again and downloads nothing twice.
func TestSyncAdoptsFiles(t *testing.T) {
	e := newEnv(t, every...)
	issue, _, _ := e.fill()
	e.must(e.sync(0))
	issue.Body, issue.UpdatedAt = "Edited", e.Clock.Now()
	e.gh.SetThread(1, issue)
	e.must(e.sync(time.Hour))
	before, err := e.State.ArchiveVersions(ctx, 1, state.ArchiveIssue, 1)
	e.must(err)
	e.must(os.WriteFile(e.dir.version(1, state.ArchiveIssue, 1, 7), []byte("{}"), 0o600))
	e.must(os.WriteFile(e.dir.version(1, state.ArchiveIssue, 1, 8)+".orig", []byte("mine"), 0o600))

	e.must(e.State.ForgetArchive(ctx, 1))
	e.gh.ResetCalls()
	e.must(e.sync(time.Hour))
	after, err := e.State.ArchiveVersions(ctx, 1, state.ArchiveIssue, 1)
	e.must(err)
	if !slices.Equal(before, after) {
		t.Errorf("versions = %+v\nwant %+v", after, before)
	}
	if n := e.gh.Count(fakegithub.AssetContent); n != 0 {
		t.Errorf("%d assets were downloaded again", n)
	}
	if a := e.assets()[51]; a.ReleaseID != 5 || a.Name != "app.zip" || a.StoredAt.IsZero() {
		t.Errorf("asset = %+v", a)
	}
	e.version(state.ArchivePull, 2, 1)
	// The first read may be cut short and adopt again; that changes nothing.
	e.must(e.a.adopt(ctx, 1))
	again, err := e.State.ArchiveVersions(ctx, 1, state.ArchiveIssue, 1)
	e.must(err)
	if !slices.Equal(before, again) {
		t.Errorf("adopted twice: %+v", again)
	}
}

func TestReadRefusesOtherDocuments(t *testing.T) {
	e := newEnv(t, state.ArchiveIssue)
	e.fill()
	e.must(e.sync(0))
	for _, content := range []string{"", "{}", `{"format":2,"kind":"issue","thread":{}}`, `{"format":1,"kind":"issue"}`, `{"format":1,"kind":"pull","thread":{}}`} {
		e.must(os.WriteFile(e.dir.version(1, state.ArchiveIssue, 1, 1), []byte(content), 0o600))
		if _, err := e.dir.Read(1, state.ArchiveIssue, 1, 1); err == nil {
			t.Errorf("%q was read", content)
		}
	}
}
