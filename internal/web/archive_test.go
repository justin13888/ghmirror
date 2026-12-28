package web

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

const hostileText = `**bold** <script>alert(1)</script> [x](javascript:alert(2)) ![pic](https://evil.example/p.png) [rel](../../secret) #12`

// archiveEnv is a repository whose archive was filled through the API.
type archiveEnv struct {
	*env
	gh *fakegithub.Server
	a  *archive.Archive
}

func newArchiveEnv(t *testing.T) *archiveEnv {
	e := &archiveEnv{env: newEnv(t, Options{})}
	e.gh = fakegithub.New(t, e.Clock)
	e.gh.AddInstallation(1, "Acme")
	e.gh.AddRepo(1, fakegithub.Repo{ID: 1, FullName: "Acme/Widget"})
	dir := archive.NewDir(e.Layout.Archive, e.Layout.Tmp)
	client, err := github.New(github.Options{
		AppID: fakegithub.AppID, Key: e.gh.Key(), APIURL: e.gh.URL, GitURL: "https://git.example",
		HTTP: &http.Client{Timeout: 10 * time.Second}, Clock: e.Clock, Logger: obs.NewLogger(&strings.Builder{}, slog.LevelError), Metrics: e.Metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.a, err = archive.New(archive.Options{
		State: e.State, Dir: dir, GitHub: client, Clock: e.Clock, Metrics: e.Metrics,
		Kinds: []state.ArchiveKind{state.ArchiveIssue, state.ArchivePull, state.ArchiveRelease},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.h = e.handler(Options{Archive: dir})
	return e
}

func (e *archiveEnv) read(after time.Duration) {
	e.t.Helper()
	e.Clock.Advance(after)
	if err := e.a.Sync(context.Background(), 1, github.RepoRef{Installation: 1, FullName: "Acme/Widget"}); err != nil {
		e.t.Fatal(err)
	}
}

func TestAcceptance_ArchiveOptIn(t *testing.T) {
	e := newArchiveEnv(t)
	// Nothing was ever read: no tab, no page.
	w := e.get("/Acme/Widget")
	if strings.Contains(w.Body.String(), "/-/issues") {
		t.Error("there is a tab for issues")
	}
	for _, p := range []string{"issues", "issues/1", "pulls", "pulls/1", "releases", "releases/1", "asset/1"} {
		wantPage(t, p, e.get("/Acme/Widget/-/"+p), http.StatusNotFound)
	}
}

func TestAcceptance_ArchivePages(t *testing.T) {
	e := newArchiveEnv(t)
	long := fixture.T0.Add(-48 * time.Hour)
	issue := fakegithub.Thread{
		Number: 1, Title: hostileMsg, Body: hostileText, Author: "ada", UpdatedAt: long, Labels: []string{"<b>.txt"},
		Comments: []fakegithub.Said{{ID: 11, Author: "bob", Body: "Me too", At: long}, {ID: 12, Body: hostileText, At: long}},
	}
	e.gh.SetThread(1, issue)
	e.gh.SetThread(1, fakegithub.Thread{Number: 3, Title: "Closed one", State: "closed", UpdatedAt: long})
	e.gh.SetThread(1, fakegithub.Thread{
		Number: 2, Pull: true, Title: "Fix", Body: "Fixes", Author: "bob", State: "closed", Merged: true, UpdatedAt: long,
		Reviews: []fakegithub.Said{
			{ID: 21, Author: "ada", State: "APPROVED", At: long}, {ID: 22, Author: "eve", State: "COMMENTED", At: long},
			{ID: 23, Author: "dan", Body: "Hm", State: "COMMENTED", At: long},
		},
		ReviewComments: []fakegithub.Said{{ID: 24, Author: "ada", Body: "Why?", Path: "src/main.go", At: long}},
	})
	content := "PK<script>alert(1)</script>"
	e.gh.SetRelease(1, fakegithub.Release{ID: 5, Tag: "v1", Name: "One", Body: hostileText, PublishedAt: long, Assets: []fakegithub.Asset{
		{ID: 51, Name: `ap"p.html`, Content: []byte(content)}, {ID: 52, Name: "bad.zip", Content: []byte("bad"), Corrupt: true},
	}})
	e.Clock.Advance(time.Second)
	if err := e.a.Sync(context.Background(), 1, github.RepoRef{Installation: 1, FullName: "Acme/Widget"}); err == nil {
		t.Fatal("the damaged asset is no error")
	}

	const base = "/Acme/Widget/-/"
	w := e.get("/Acme/Widget")
	wantPage(t, "summary", w, http.StatusOK, `href="/Acme/Widget/-/issues">Issues</a>`, `/-/pulls">Pull requests</a>`, `/-/releases">Releases</a>`)
	w = e.get(base + "issues")
	wantPage(t, "issues", w, http.StatusOK, `class="active">Issues`, `href="/Acme/Widget/-/issues/1"`, "Closed one", "&lt;script&gt;alert(3)")
	if strings.Contains(w.Body.String(), "Fix") {
		t.Error("a pull request is among the issues")
	}
	w = e.get(base + "issues?state=closed")
	wantPage(t, "closed", w, http.StatusOK, "Closed one", "<strong>closed</strong>")
	if strings.Contains(w.Body.String(), "/-/issues/1\"") {
		t.Error("an open issue is among the closed ones")
	}
	wantPage(t, "beyond", e.get(base+"issues?page=99&state=nonsense"), http.StatusOK, "none here")
	w = e.get(base + "issues/1")
	wantPage(t, "issue", w, http.StatusOK, "<strong>bold</strong>", "ada", "Me too", "a deleted account", "https://github.com/", `href="https://evil.example/p.png"`)
	if strings.Contains(w.Body.String(), "secret") && strings.Contains(w.Body.String(), `href="../`) {
		t.Error("a relative link was kept")
	}
	w = e.get(base + "pulls/2")
	wantPage(t, "pull", w, http.StatusOK, "merged by", "acme:work", "approved these changes", "Hm", "src/main.go:7", "-old", "commented on the diff")
	if strings.Contains(w.Body.String(), "eve") {
		t.Error("a review without words is shown")
	}
	wantPage(t, "releases", e.get(base+"releases"), http.StatusOK, "One", "The last read failed", "SHA-256")
	wantPage(t, "release", e.get(base+"releases/5"), http.StatusOK, `href="/Acme/Widget/-/asset/51"`, "not fetched: ", "sha256:")

	// An asset is only ever a download.
	w = e.get(base + "asset/51")
	if h := w.Header(); w.Code != http.StatusOK || w.Body.String() != content || h.Get("Content-Type") != "application/octet-stream" ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "attachment; filename=") {
		t.Errorf("asset: %d %q %v", w.Code, w.Body.String(), h)
	}
	for _, p := range []string{
		"asset/52", "asset/99", "asset/0", "asset/x", "asset/051", "issues/2", "issues/x", "issues/-1", "issues/1?version=2",
		"issues/1?version=x", "issues/", "issues/1/2", "releases/9", "pulls/1", "asset",
	} {
		wantPage(t, p, e.get(base+p), http.StatusNotFound)
	}

	// An older version, and a deletion.
	issue.Body, issue.UpdatedAt = "Edited since", e.Clock.Now()
	e.gh.SetThread(1, issue)

	e.gh.DeleteRelease(1, 5)
	e.read(time.Hour)
	wantPage(t, "edited", e.get(base+"issues/1"), http.StatusOK, "Edited since", "2 versions", `href="/Acme/Widget/-/issues/1?version=1"`)
	wantPage(t, "older", e.get(base+"issues/1?version=1"), http.StatusOK, "This is an older version", "<strong>bold</strong>")
	wantPage(t, "deleted release", e.get(base+"releases/5"), http.StatusOK, "Deleted on GitHub")
	wantPage(t, "deleted release in the list", e.get(base+"releases"), http.StatusOK, "deleted upstream")
	wantPage(t, "its asset", e.get(base+"asset/51"), http.StatusOK)

}

// A long discussion has pages, and one page's markdown a common limit.
func TestThreadPages(t *testing.T) {
	e := newArchiveEnv(t)
	long := fixture.T0.Add(-48 * time.Hour)
	issue := fakegithub.Thread{Number: 1, Title: "Long", UpdatedAt: long}
	for n := range int64(120) {
		issue.Comments = append(issue.Comments, fakegithub.Said{ID: n + 1, Author: "ada", Body: fmt.Sprintf("comment-%03d", n), At: long.Add(time.Duration(n) * time.Minute)})
	}
	e.gh.SetThread(1, issue)
	e.read(time.Hour)
	const at = "/Acme/Widget/-/issues/1"
	w := e.get(at)
	wantPage(t, "first page", w, http.StatusOK, "comment-000", "comment-049", `href="/Acme/Widget/-/issues/1?page=2"`)
	if strings.Contains(w.Body.String(), "comment-050") {
		t.Error("the first page has more than 50 comments")
	}
	wantPage(t, "last page", e.get(at+"?page=99"), http.StatusOK, "comment-119", "page 3")
	issue.UpdatedAt, issue.Body = e.Clock.Now(), "new"
	e.gh.SetThread(1, issue)
	e.read(time.Hour)
	wantPage(t, "older version", e.get(at+"?version=1"), http.StatusOK, `?version=1&amp;page=2"`)

	p, cancel := e.h.proseWriter(context.Background())
	defer cancel()
	if got := p.render("**x**"); got.HTML == "" {
		t.Errorf("rendered: %+v", got)
	}
	p.left = 1
	if got := p.render("**y**"); got.HTML != "" || got.Text != "**y**" {
		t.Errorf("over the limit: %+v", got)
	}
	if got := p.render("**x**"); got.Text != "**x**" {
		t.Errorf("after it: %+v", got)
	}
}

// The storage pages count the archive, and leave it out where there is none.
func TestStoragePagesShowTheArchive(t *testing.T) {
	e := newArchiveEnv(t)
	u := &usageEnv{env: e.env}
	u.measured(1, state.UsageBytes{GitLive: 3 * mib})
	u.sum()
	for _, p := range []string{"/-/storage", "/-/storage/acme", "/Acme/Widget/-/storage"} {
		if w := e.get(p); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "s-archive") {
			t.Errorf("%s: %d, with an empty archive in it", p, w.Code)
		}
	}
	at := e.Clock.Now()
	item := state.ArchiveItem{Kind: state.ArchiveIssue, Number: 1, Version: 1, CreatedAt: at, UpdatedAt: at, ActivityAt: at, FetchedAt: at}
	u.must(e.State.PutArchiveItem(context.Background(), 1, item, 2*mib))
	item.Version = 2
	u.must(e.State.PutArchiveItem(context.Background(), 1, item, 5*mib))
	u.sum()
	for _, p := range []string{"/-/storage", "/-/storage/acme", "/Acme/Widget/-/storage"} {
		wantPage(t, p, e.get(p), http.StatusOK, "s-archive", "7.0 MiB", "of it retained 2.0 MiB", "10.0 MiB")
	}
	wantPage(t, "parts", e.get("/Acme/Widget/-/storage"), http.StatusOK, "s-archive-retained", "Superseded or deleted issues")
}
