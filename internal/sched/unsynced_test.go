//go:build unix

package sched

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/justin13888/ghmirror/internal/githttp"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// What the scheduler leaves behind when a first sync fails must not be
// served as a repository (issue #22): the mirror directory is kept for the
// retry, the row has no success, and git gets 503 until a sync completes.
// A repository that is empty upstream completes its sync and is served.
func TestFirstSyncFailureIsNotServedAsAnEmptyRepository(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	broken := e.add(1, 10, "acme/broken")
	e.up.Create("acme/empty") // no commit, no ref
	e.gh.AddRepo(1, fakegithub.Repo{ID: 11, FullName: "acme/empty"})
	// Upstream does not serve the repository: its very first fetch fails.
	broken.Rename("acme/elsewhere")

	advertised := func(repo string) (int, string) {
		t.Helper()
		// Built per request: a restart builds its handler anew too.
		h, err := githttp.New(githttp.Options{State: e.state, Mirror: e.mirrors, Git: e.git, Metrics: e.metrics})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet,
			"/"+repo+".git/info/refs?service=git-upload-pack", nil))
		return w.Code, w.Header().Get("Retry-After")
	}

	if res := e.cycle(); !res.Completed || res.Failed != 1 || res.OK != 1 {
		t.Fatalf("first cycle = %+v\n%s", res, e.logs.String())
	}
	row := e.row(10)
	if row.Status != state.StatusFailing || !row.LastSuccessAt.IsZero() || row.LastError == "" {
		t.Fatalf("row after the failed first sync = %+v", row)
	}
	// The directory stays, for the retry; it is not a mirror yet.
	if !e.hasDir(10) {
		t.Fatal("the failed first sync left no mirror directory: this test no longer covers the empty one")
	}
	if mirrored, err := e.mirror(10).Mirrored(context.Background(), row.LastSuccessAt); err != nil || mirrored {
		t.Fatalf("Mirrored after a failed first sync = %v, %v", mirrored, err)
	}
	if code, retry := advertised("acme/broken"); code != http.StatusServiceUnavailable || retry == "" {
		t.Errorf("git after a failed first sync: %d, Retry-After %q; want 503 with Retry-After", code, retry)
	}
	// Empty upstream, synced: served, as the empty repository it is.
	if row := e.row(11); row.Status != state.StatusOK || row.LastSuccessAt.IsZero() {
		t.Fatalf("row of the empty repository = %+v", row)
	}
	if code, _ := advertised("acme/empty"); code != http.StatusOK {
		t.Errorf("git for a synced, empty repository: %d, want 200", code)
	}

	// A restart changes nothing about it.
	e.start()
	if code, _ := advertised("acme/broken"); code != http.StatusServiceUnavailable {
		t.Errorf("git after a restart, still never synced: %d, want 503", code)
	}

	broken.Rename("acme/broken")
	e.clock.Advance(MaxBackoff)
	e.healthy()
	if code, _ := advertised("acme/broken"); code != http.StatusOK {
		t.Errorf("git after the first successful sync: %d, want 200", code)
	}
	e.assertMirrored(10, broken)
}
