package archive

import (
	"slices"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// Turned off, a repository's issues are neither listed nor there; they are
// not deleted, and retention keeps them.
func TestIssuesTurnedOff(t *testing.T) {
	const window = 30 * 24 * time.Hour
	e := newEnv(t, state.ArchiveIssue, state.ArchivePull)
	e.fill()
	e.must(e.sync(0))
	check := func() {
		t.Helper()
		if !e.item(state.ArchiveIssue, 1).DeletedAt.IsZero() {
			t.Error("the issue counts as deleted")
		}
		if s := e.syncOf(state.ArchiveIssue); s.LastError != "" || !s.FullAt.Equal(e.Clock.Now()) {
			t.Errorf("issues: %+v", s)
		}
	}
	e.gh.DisableIssues(1)
	e.gh.ResetCalls()
	e.must(e.sync(25 * time.Hour))
	check()
	if n := e.gh.Count(fakegithub.Issue); n != 1 {
		t.Errorf("%d issues were asked for", n) // or nothing was put to the test
	}
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Issues, Status: 410})
	e.must(e.sync(25 * time.Hour))
	check()
	e.Clock.Advance(2 * window)
	if got, err := e.a.Expire(ctx, e.Clock.Now().Add(-window)); err != nil || got.Items != 0 {
		t.Errorf("removed: %+v, %v", got, err)
	}
	e.version(state.ArchiveIssue, 1, 1)
}

// Turned off while they are read, pull requests are not deleted either.
func TestPullsTurnedOffDuringARead(t *testing.T) {
	e := newEnv(t, state.ArchivePull)
	for n := range int64(2) {
		e.gh.SetThread(1, fakegithub.Thread{Number: n + 1, Pull: true, UpdatedAt: long, Comments: []fakegithub.Said{said(n+10, "x", long)}})
	}
	e.must(e.sync(0))
	for n := range int64(2) {
		e.gh.SetThread(1, fakegithub.Thread{Number: n + 1, Pull: true, UpdatedAt: long})
	}
	e.onRoom = func() { e.gh.DisablePulls(1) }
	e.must(e.sync(25 * time.Hour))
	e.version(state.ArchivePull, 2, 2)
	if !e.item(state.ArchivePull, 1).DeletedAt.IsZero() {
		t.Error("a pull request counts as deleted")
	}
}

// Turned off before a read starts, pull requests are not listed. That is no
// failure, and they are not deleted.
func TestPullsTurnedOffBeforeARead(t *testing.T) {
	e := newEnv(t, state.ArchivePull)
	e.fill()
	e.must(e.sync(0))
	e.gh.DisablePulls(1)
	for _, after := range []time.Duration{time.Hour, 25 * time.Hour} {
		e.gh.ResetCalls()
		e.must(e.sync(after))
		if n := e.gh.Count(fakegithub.Pulls); n != 1 {
			t.Errorf("the pull requests were listed %d times", n) // or nothing was put to the test
		}
		if s := e.syncOf(state.ArchivePull); s.LastError != "" || !s.SyncedAt.Equal(e.Clock.Now()) {
			t.Errorf("pull requests: %+v", s)
		}
	}
	if !e.item(state.ArchivePull, 2).DeletedAt.IsZero() {
		t.Error("the pull request counts as deleted")
	}
}

// A listing of pull requests that is not there for any other reason is an
// error.
func TestPullsNotListed(t *testing.T) {
	missing := fakegithub.Fault{Endpoint: fakegithub.Pulls, Status: 404}
	for name, tc := range map[string]struct {
		upstream func(e *env)
		// unrecorded: the read goes on with the next call.
		unrecorded bool
	}{
		"turned on": {upstream: func(e *env) { e.gh.Inject(missing) }},
		"off in another repository of that name": {upstream: func(e *env) {
			e.gh.UpdateRepo(1, func(r *fakegithub.Repo) { r.FullName = "acme/new" })
			e.gh.AddRepo(1, fakegithub.Repo{ID: 2, FullName: "acme/app"})
			e.gh.DisablePulls(2)
		}},
		"the repository is not there": {upstream: func(e *env) {
			e.gh.DisablePulls(1)
			e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.OneRepo, Status: 404})
		}},
		"the rate is limited": {unrecorded: true, upstream: func(e *env) {
			e.gh.DisablePulls(1)
			e.gh.Inject(fakegithub.Fault{
				Endpoint: fakegithub.OneRepo, Status: 429, Header: map[string]string{"Retry-After": "3600"},
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, state.ArchivePull)
			e.fill()
			e.must(e.sync(0))
			before := e.syncOf(state.ArchivePull)
			tc.upstream(e)
			if err := e.sync(25 * time.Hour); err == nil {
				t.Error("no error")
			}
			s := e.syncOf(state.ArchivePull)
			if !s.SyncedAt.Equal(before.SyncedAt) || (s.LastError == "") != tc.unrecorded || s.AttemptedAt.Equal(before.AttemptedAt) != tc.unrecorded {
				t.Errorf("pull requests: %+v, before %+v", s, before)
			}
			if !e.item(state.ArchivePull, 2).DeletedAt.IsZero() {
				t.Error("the pull request counts as deleted")
			}
		})
	}
}

// A read keeps the name it started with. Under the old name of a renamed
// repository nothing is there, which deletes nothing.
func TestRenameDuringARead(t *testing.T) {
	for name, after := range map[string]func(e *env){
		"renamed": func(*env) {},
		"the name taken by another": func(e *env) {
			e.gh.AddRepo(1, fakegithub.Repo{ID: 2, FullName: "acme/app"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, kind := range []state.ArchiveKind{state.ArchiveIssue, state.ArchiveRelease} {
				t.Run(string(kind), func(t *testing.T) {
					e := newEnv(t, kind)
					issue, _, release := e.fill()
					other := issue
					other.Number = 3
					e.gh.SetThread(1, other)
					e.gh.SetRelease(1, fakegithub.Release{ID: 6, Tag: "v2", PublishedAt: long})
					e.must(e.sync(0))

					// Issue 3 and release 5 are stored again, and after that
					// issue 1 and release 6 are asked for.
					issue.Comments, other.Comments = nil, nil
					e.gh.SetThread(1, issue)
					e.gh.SetThread(1, other)
					release.Body = "Better"
					e.gh.SetRelease(1, release)
					e.gh.DeleteRelease(1, 6)
					e.onRoom = func() {
						e.gh.UpdateRepo(1, func(r *fakegithub.Repo) { r.FullName = "acme/new" })
						after(e)
					}
					if err := e.sync(25 * time.Hour); err == nil {
						t.Error("no error")
					}
					items, err := e.State.ArchiveItems(ctx, 1, kind, "", 0, -1)
					e.must(err)
					if len(items) != 2 || slices.ContainsFunc(items, func(i state.ArchiveItem) bool { return !i.DeletedAt.IsZero() }) {
						t.Errorf("items = %+v", items)
					}

					// Under the new name the read is made up for.
					e.Clock.Advance(time.Hour)
					e.must(e.a.Sync(ctx, 1, github.RepoRef{Installation: 1, FullName: "acme/new"}))
					if kind == state.ArchiveIssue {
						e.version(kind, 1, 2)
					} else if e.item(kind, 6).DeletedAt.IsZero() {
						t.Error("the deleted release was not noticed")
					}
				})
			}
		})
	}
}
