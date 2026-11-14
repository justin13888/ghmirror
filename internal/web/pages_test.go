package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

func TestListAndSearch(t *testing.T) {
	e := newEnv(t, Options{})
	e.Add(2, "acme/pending")
	ctx := context.Background()
	if _, err := e.State.RecordFailure(ctx, 2, e.Clock.Now(), "fetch: <b>boom</b>", e.Clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	w := e.get("/")
	wantPage(t, "/", w, http.StatusOK,
		`<a href="/Acme/Widget">Acme/Widget</a>`, `<a href="/acme/pending">acme/pending</a>`,
		"status-ok", "status-failing", "fetch: &lt;b&gt;boom&lt;/b&gt;", "just now", "KiB", "private",
		"&lt;b onmouseover=alert(5)&gt;Mallory&lt;/b&gt;", `name="csrf" value="tok&lt;en"`)

	w = e.get("/?q=WIDG")
	wantPage(t, "/?q=WIDG", w, http.StatusOK, "Acme/Widget", `value="WIDG"`)
	if strings.Contains(w.Body.String(), "acme/pending") {
		t.Error("search did not filter")
	}
	wantPage(t, "search miss", e.get("/?q=zzz"), http.StatusOK, "No repository matches")
	hostile := "/?q=" + url.QueryEscape(`"><script>alert(1)</script>`)
	wantPage(t, "hostile search", e.get(hostile), http.StatusOK, `value="&#34;&gt;&lt;script&gt;`)
	wantPage(t, "long search", e.get("/?q="+strings.Repeat("a", maxQuery+1)), http.StatusBadRequest)
	wantPage(t, "bad utf-8", e.get("/?q=%ff"), http.StatusBadRequest)
}

// Two repositories holding one name are both reachable from the list: by
// ID, since the bare name can only lead to one of them.
func TestListShadowedNames(t *testing.T) {
	e := newEnv(t, Options{})
	ctx := context.Background()
	if err := e.State.SetStatus(ctx, 1, state.StatusOrphaned, e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	u := e.Add(7, "acme/widget")
	u.Commit("main", "the new holder")
	e.Sync(7, u)

	w := e.get("/")
	wantPage(t, "/", w, http.StatusOK, `href="/Acme/Widget~1"`, `href="/acme/widget~7"`, "status-orphaned")
	// The orphan keeps being served, with links that stay on it.
	w = e.get("/Acme/Widget~1")
	wantPage(t, "orphan by id", w, http.StatusOK, `/Acme/Widget~1/-/tree/main/src`, testPublicURL+"/Acme/Widget~1.git")
	wantPage(t, "orphan tree", e.get("/Acme/Widget~1/-/tree/main/src"), http.StatusOK, "main.go")
	// The bare name goes to the active holder.
	wantPage(t, "active by name", e.get("/acme/widget"), http.StatusOK, "the new holder")
}

func TestStatusPage(t *testing.T) {
	e := newEnv(t, Options{})
	e.Add(2, "acme/broken")
	ctx := context.Background()
	if _, err := e.State.RecordFailure(ctx, 2, e.Clock.Now(), "no route to host", e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	failing, err := e.State.ListRepos(ctx, state.ListFilter{Statuses: []state.Status{state.StatusFailing}})
	if err != nil || len(failing) != 1 {
		t.Fatalf("failing = %v, %v", failing, err)
	}

	// Without a scheduler the state DB still answers.
	w := e.get("/-/status")
	wantPage(t, "replica status", w, http.StatusOK, "does not sync", "status-failing", "acme/broken", "no route to host")

	e.h = e.handler(Options{Status: stubStatus{status: SyncStatus{
		LastCycle:    e.Clock.Now().Add(-5 * time.Minute),
		PausedReason: "disk guard: <1% free",
		Counts:       map[state.Status]int{state.StatusOK: 41, state.StatusFailing: 1},
		Failing:      failing,
	}}})
	w = e.get("/-/status")
	wantPage(t, "status", w, http.StatusOK, "5m ago", "Syncing is paused: disk guard: &lt;1% free",
		`<td class="num">41</td>`, "acme/broken")

	e.h = e.handler(Options{Status: stubStatus{status: SyncStatus{}}})
	wantPage(t, "idle status", e.get("/-/status"), http.StatusOK, "never", "No repositories.", "None.")

	e.h = e.handler(Options{Status: stubStatus{err: errors.New("scheduler down: secret detail")}})
	w = e.get("/-/status")
	wantPage(t, "status error", w, http.StatusInternalServerError, "Something went wrong")
	if strings.Contains(w.Body.String(), "secret detail") {
		t.Error("an internal error reached the page")
	}
}

func TestSummaryAndTree(t *testing.T) {
	e := newEnv(t, Options{})
	w := e.get("/Acme/Widget")
	wantPage(t, "summary", w, http.StatusOK,
		"git clone "+testPublicURL+"/Acme/Widget.git", `href="/auth/credential"`,
		"On <strong>main</strong>", `href="/Acme/Widget/-/tree/main/src"`, `href="/Acme/Widget/-/blob/main/README.md"`,
		// The hostile file name is a link text and a URL segment, escaped as each.
		"&lt;script&gt;alert(1);&lt;b&gt;.txt", `/-/blob/main/%3Cscript%3Ealert%281%29%3B%3Cb%3E.txt`,
		// The hostile commit subject.
		"&lt;script&gt;alert(3)&lt;/script&gt; &amp; &lt;img",
		// README: rendered, raw HTML dropped, links rewritten or removed.
		"<h1>Widget</h1>", "<em>text</em>", `<a href="/Acme/Widget/-/blob/main/docs/guide.md">relative link</a>`,
		`<img src="/Acme/Widget/-/raw/main/image.png" alt="image">`, `<a href="https://evil.example/track.png">remote</a>`,
		`<a href="https://example.com/auto">`, `<td align="right">2</td>`, "click me", "<!-- raw HTML omitted -->")
	if body := w.Body.String(); strings.Contains(body, "etc/passwd") || strings.Contains(body, "alert(7)") {
		t.Error("a link out of the repository or to a script survived")
	}

	// The same repository under any case, and the clone URL in a browser.
	wantPage(t, "lower case", e.get("/acme/widget"), http.StatusOK, "<h1>Widget</h1>")
	w = e.get("/acme/widget.git")
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/Acme/Widget" {
		t.Errorf(".git redirect: %d %q", w.Code, w.Header().Get("Location"))
	}

	w = e.get("/Acme/Widget/-/tree/main/docs")
	wantPage(t, "tree", w, http.StatusOK, "guide.md", `<a href="/Acme/Widget/-/tree/main">root</a>`,
		// A README that is not markdown is shown as text.
		`<pre class="plain">plain &lt;b&gt;readme&lt;/b&gt;`)
	wantPage(t, "tree default rev", e.get("/Acme/Widget/-/tree"), http.StatusOK, "README.md")
	wantPage(t, "tree trailing slash", e.get("/Acme/Widget/-/tree/main/"), http.StatusOK, "README.md")
	wantPage(t, "tree by sha", e.get("/Acme/Widget/-/tree/"+e.first), http.StatusOK, "old.txt")
	wantPage(t, "unicode dir", e.get("/Acme/Widget/-/tree/main/"+url.PathEscape("sp ace")), http.StatusOK, "ü ñ.txt")
	wantPage(t, "tag", e.get("/Acme/Widget/-/tree/v1.0"), http.StatusOK, "old.txt")

	// A ref with slashes against a path: the longest ref name wins, and a
	// directory that merely shares the prefix is still a directory.
	wantPage(t, "slashed ref", e.get("/Acme/Widget/-/tree/feature/x/y/z"), http.StatusOK, "file.txt", "<strong>feature/x/y</strong>")
	wantPage(t, "dir like a ref", e.get("/Acme/Widget/-/tree/main/feature"), http.StatusOK, "note.md")
	wantPage(t, "hostile branch", e.get("/Acme/Widget/-/tree/"+url.PathEscape(hostileBranch)), http.StatusOK,
		"&#34;&gt;&lt;script&gt;alert(2)&lt;b&gt;", "old.txt")

	// A file under /tree/ and a directory under /blob/ lead to each other.
	w = e.get("/Acme/Widget/-/tree/main/src/main.go")
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/Acme/Widget/-/blob/main/src/main.go" {
		t.Errorf("tree of a file: %d %q", w.Code, w.Header().Get("Location"))
	}
	w = e.get("/Acme/Widget/-/blob/main/src")
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/Acme/Widget/-/tree/main/src" {
		t.Errorf("blob of a directory: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// notFound are requests for things that do not exist, or that try to leave
// the repository or to make git parse a revision expression.
var notFound = []string{
	"/nobody/nothing", "/nobody/nothing/-/tree/main", "/Acme/Widget~2", "/Acme/Widget~x", "/Acme",
	"/Acme/Widget/", "/Acme/Widget/tree/main", "/Acme/Widget/-/", "/Acme/Widget/-/nope", "/Acme/Widget/-/refs/x",
	"/Acme/Widget/-/tree/nope", "/Acme/Widget/-/tree/main/nope", "/Acme/Widget/-/blob/main/nope.txt",
	"/Acme/Widget/-/raw/main", "/Acme/Widget/-/raw/main/src", "/Acme/Widget/-/raw/main/nope",
	"/Acme/Widget/-/tree/main/../../../etc", "/Acme/Widget/-/blob/main/src/../../../../etc/passwd",
	"/Acme/Widget/-/raw/main/%2e%2e/%2e%2e/etc/passwd", "/Acme/Widget/-/tree/main//src", "/Acme/Widget/-/tree/main/./src",
	"/Acme/Widget/-/raw/main/src%00/main.go", "/Acme/Widget/-/blob/main/src/main.go/",
	"/Acme/Widget/-/tree/HEAD", "/Acme/Widget/-/tree/main~1", "/Acme/Widget/-/tree/main%5E", "/Acme/Widget/-/tree/main@%7B1%7D",
	"/Acme/Widget/-/tree/--help", "/Acme/Widget/-/tree/-n", "/Acme/Widget/-/tree/refs/heads/main",
	"/Acme/Widget/-/tree/refs/ghmirror/incoming/heads/main", "/Acme/Widget/-/tree/main:README.md",
	"/Acme/Widget/-/tree/0000000000000000000000000000000000000000", "/Acme/Widget/-/tree/" + "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
	"/Acme/Widget/-/commits/nope", "/Acme/Widget/-/commits/main/src", "/Acme/Widget/-/commit/main", "/Acme/Widget/-/commit/abc",
	"/Acme/Widget/-/commit/0000000000000000000000000000000000000000", "/Acme/Widget/-/commit/--all",
	"/Acme/Widget/-/snapshot/abc", "/Acme/Widget/-/snapshot/-1", "/Acme/Widget/-/snapshot/01", "/Acme/Widget/-/snapshot/1",
	"/Acme/Widget/-/snapshot/99999999999999999999", "/Acme/Widget/-/bundle?at=2000-01-01T00:00:00Z",
	"/-/nope", "/-/status/x", "/static/style.css", "/auth/login",
}

func TestNotFoundAndRefusals(t *testing.T) {
	e := newEnv(t, Options{})
	for _, target := range notFound {
		if w := e.get(target); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", target, w.Code)
		}
	}
	wantPage(t, "bad bundle time", e.get("/Acme/Widget/-/bundle?at=yesterday"), http.StatusBadRequest)
	wantPage(t, "no bundle time", e.get("/Acme/Widget/-/bundle"), http.StatusBadRequest)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		w := e.do(method, "/Acme/Widget")
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: status %d", method, w.Code)
		}
	}
	if w := e.do(http.MethodHead, "/Acme/Widget"); w.Code != http.StatusOK {
		t.Errorf("HEAD: status %d", w.Code)
	}
}

// Repositories without browsable data each get a page that says why.
func TestRepositoriesWithoutData(t *testing.T) {
	e := newEnv(t, Options{})
	ctx := context.Background()
	e.Add(2, "acme/pending")
	e.Add(3, "acme/skipped")
	e.Add(4, "acme/gone")
	e.Add(5, "acme/failing")
	empty := e.Add(6, "acme/empty")
	e.Sync(6, empty)
	for id, status := range map[int64]state.Status{3: state.StatusSkipped, 4: state.StatusExpired} {
		if err := e.State.SetStatus(ctx, id, status, e.Clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.State.RecordFailure(ctx, 5, e.Clock.Now(), "boom", e.Clock.Now()); err != nil {
		t.Fatal(err)
	}

	wantPage(t, "pending", e.get("/acme/pending"), http.StatusOK, "has not been mirrored yet", "status-pending")
	wantPage(t, "skipped", e.get("/acme/skipped"), http.StatusOK, "excluded by the mirror", "status-skipped")
	wantPage(t, "failing", e.get("/acme/failing"), http.StatusOK, "has not succeeded yet")
	// An expired repository answers only to its ID.
	wantPage(t, "expired by name", e.get("/acme/gone"), http.StatusNotFound, "Repository not found")
	wantPage(t, "expired by id", e.get("/acme/gone~4"), http.StatusOK, "removed after the retention window", "status-expired")
	w := e.get("/acme/pending")
	if strings.Contains(w.Body.String(), `class="tabs"`) {
		t.Error("a repository without data shows tabs that lead nowhere")
	}
	for _, page := range []string{"tree/main", "blob/main/x", "raw/main/x", "commits/main", "refs", "history", "snapshot/5", "bundle?at=2030-01-01T00:00:00Z"} {
		wantPage(t, page, e.get("/acme/pending/-/"+page), http.StatusNotFound, "Nothing to browse")
	}

	wantPage(t, "empty", e.get("/acme/empty"), http.StatusOK, "This repository is empty", "git clone")
	wantPage(t, "empty tree", e.get("/acme/empty/-/tree"), http.StatusNotFound, "Empty repository")
	wantPage(t, "empty commits", e.get("/acme/empty/-/commits"), http.StatusNotFound)
	wantPage(t, "empty refs", e.get("/acme/empty/-/refs"), http.StatusOK, "None.")
	wantPage(t, "empty history", e.get("/acme/empty/-/history"), http.StatusOK, "Nothing has been observed")
	wantPage(t, "empty bundle", e.get("/acme/empty/-/bundle?at=2030-01-01T00:00:00Z"), http.StatusNotFound)

	// A repository with files but no README renders without one.
	bare := e.Add(8, "acme/noreadme")
	bare.Commit("main", "only a file")
	e.Sync(8, bare)
	w = e.get("/acme/noreadme")
	wantPage(t, "no readme", w, http.StatusOK, "file-")
	if strings.Contains(w.Body.String(), `class="card readme"`) {
		t.Error("a README section without a README")
	}
}
