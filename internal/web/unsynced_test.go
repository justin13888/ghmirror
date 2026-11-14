package web

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// A repository whose first sync has not completed is "not mirrored yet" on
// its page and in the list, with its last error, and is offered no clone
// URL (issue #22); the mirror directory a failed first sync left behind
// does not make it look mirrored.
func TestNeverSyncedRepositoryIsNotOfferedForCloning(t *testing.T) {
	e := newEnv(t, Options{})
	ctx := context.Background()
	e.Add(2, "acme/first-failing")
	if _, err := e.Mirror.Init(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := e.State.RecordFailure(ctx, 2, e.Clock.Now(), "boom: could not read from remote", e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.Add(3, "acme/first-pending")
	if _, err := e.Mirror.Init(ctx, 3); err != nil {
		t.Fatal(err)
	}
	e.Sync(4, e.Add(4, "acme/empty"))
	// Mirrored, but with no success recorded: the state DB was lost.
	adopted := e.Add(5, "acme/adopted")
	adopted.Commit("main", "kept")
	repo, err := e.Mirror.Init(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Sync(ctx, adopted.URL(), &gitx.Credentials{
		Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword,
	}); err != nil {
		t.Fatal(err)
	}

	for name, fragments := range map[string][]string{
		"/acme/first-failing": {"Not mirrored yet", "has not succeeded yet", "boom: could not read from remote"},
		"/acme/first-pending": {"Not mirrored yet", "has not been mirrored yet"},
	} {
		w := e.get(name)
		wantPage(t, name, w, http.StatusOK, fragments...)
		body := w.Body.String()
		if strings.Contains(body, "git clone") || strings.Contains(body, ".git") {
			t.Errorf("%s offers a clone URL before the first sync:\n%s", name, body)
		}
		if strings.Contains(body, `class="tabs"`) {
			t.Errorf("%s shows tabs that lead to an empty repository", name)
		}
		for _, page := range []string{"tree/main", "commits/main", "refs", "history", "bundle?at=2030-01-01T00:00:00Z"} {
			wantPage(t, name+"/-/"+page, e.get(name+"/-/"+page), http.StatusNotFound, "Not mirrored yet")
		}
	}
	// Synced and empty, and mirrored without a recorded success, are served.
	wantPage(t, "empty", e.get("/acme/empty"), http.StatusOK, "This repository is empty", "git clone")
	wantPage(t, "adopted", e.get("/acme/adopted"), http.StatusOK, "git clone", "kept")

	list := e.get("/").Body.String()
	if n := strings.Count(list, "not mirrored yet"); n != 3 {
		// The two above and the adopted one, whose row has no success yet:
		// the list goes by the state DB alone.
		t.Errorf("the list marks %d repositories as not mirrored yet, want 3:\n%s", n, list)
	}
	for _, name := range []string{"acme/first-failing", "acme/first-pending"} {
		_, row, _ := strings.Cut(list, ">"+name+"</a>")
		row, _, _ = strings.Cut(row, "</tr>")
		if !strings.Contains(row, "not mirrored yet") {
			t.Errorf("the list row of %s does not say it is not mirrored yet: %s", name, row)
		}
	}
	_, row, _ := strings.Cut(list, ">acme/empty</a>")
	if row, _, _ = strings.Cut(row, "</tr>"); strings.Contains(row, "not mirrored yet") {
		t.Errorf("the synced, empty repository is listed as not mirrored: %s", row)
	}
	if !strings.Contains(list, "boom: could not read from remote") {
		t.Error("the list does not show the last error of the failing first sync")
	}
}
