package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

func TestRefsPage(t *testing.T) {
	e := newEnv(t, Options{})
	w := e.get("/Acme/Widget/-/refs")
	wantPage(t, "refs", w, http.StatusOK,
		"<h2>Branches</h2>", "<h2>Tags</h2>",
		`<a href="/Acme/Widget/-/tree/main">main</a>`, `<a href="/Acme/Widget/-/commits/main">commits</a>`,
		`<a href="/Acme/Widget/-/tree/feature/x/y">feature/x/y</a>`,
		`<a href="/Acme/Widget/-/tree/v1.0">v1.0</a>`, "release",
		// The hostile branch: escaped as text, percent-encoded as a URL.
		"&#34;&gt;&lt;script&gt;alert(2)&lt;b&gt;", `/-/tree/%22%3E%3Cscript%3Ealert%282%29%3Cb%3E"`)
	// Every link on the page leads somewhere.
	for _, href := range hrefs(w.Body.String(), "/Acme/Widget/-/") {
		if got := e.get(href); got.Code != http.StatusOK {
			t.Errorf("%s: status %d", href, got.Code)
		}
	}
}

// hrefs returns the link targets on a page that start with prefix.
func hrefs(body, prefix string) []string {
	var out []string
	for _, part := range strings.Split(body, `href="`)[1:] {
		target, _, _ := strings.Cut(part, `"`)
		if strings.HasPrefix(target, prefix) {
			out = append(out, strings.ReplaceAll(target, "&amp;", "&"))
		}
	}
	return out
}

// rewrite makes upstream discard history: main is force-pushed, one branch
// is deleted, the hostile one too. It returns the time before the change.
func (e *env) rewrite() time.Time {
	e.t.Helper()
	before := e.Clock.Now()
	e.up.ForcePush("main", "rewritten")
	e.up.DeleteRef("refs/heads/feature/x/y")
	e.up.DeleteRef("refs/heads/" + hostileBranch)
	e.Sync(1, e.up)
	return before
}

func TestHistoryAndSnapshot(t *testing.T) {
	e := newEnv(t, Options{})
	before := e.rewrite()
	ts := strconv.FormatInt(before.Unix(), 10)
	archiveTS := strconv.FormatInt(e.Clock.Now().Unix(), 10)

	w := e.get("/Acme/Widget/-/history")
	wantPage(t, "history", w, http.StatusOK,
		"change-force", "change-delete", "change-create", "<strong>main</strong>", "<strong>tag v1.0</strong>",
		`href="/Acme/Widget/-/snapshot/`+ts+`"`,
		"refs/ghmirror/archive/"+archiveTS+"/heads/main",
		"git fetch "+testPublicURL+"/Acme/Widget.git refs/ghmirror/archive/"+archiveTS+"/heads/feature/x/y",
		// A ref name a shell would act on is quoted in the command.
		"git fetch "+testPublicURL+"/Acme/Widget.git &#39;refs/ghmirror/archive/"+archiveTS+"/heads/&#34;&gt;&lt;script&gt;",
		// The discarded tip is still a commit page.
		`href="/Acme/Widget/-/commit/`+e.tip+`"`)
	wantPage(t, "discarded commit", e.get("/Acme/Widget/-/commit/"+e.tip), http.StatusOK, e.tip)
	wantPage(t, "past the end", e.get("/Acme/Widget/-/history?page=3"), http.StatusOK, "Nothing has been observed", `rel="prev"`)

	// The ref map as it was before the rewrite, linked by SHA.
	w = e.get("/Acme/Widget/-/snapshot/" + ts)
	wantPage(t, "snapshot", w, http.StatusOK,
		"Default branch: <strong>main</strong>", "feature/x/y", "tag v1.0",
		`href="/Acme/Widget/-/tree/`+e.tip+`"`, `href="/Acme/Widget/-/commits/`+e.side+`"`,
		`href="/Acme/Widget/-/bundle?at=`, "Acme-Widget-20260101T000010Z.bundle")
	for _, href := range hrefs(w.Body.String(), "/Acme/Widget/-/tree/") {
		if got := e.get(href); got.Code != http.StatusOK {
			t.Errorf("%s: status %d", href, got.Code)
		}
	}
	// A time between two snapshots shows the one in effect then.
	wantPage(t, "between", e.get("/Acme/Widget/-/snapshot/"+strconv.FormatInt(before.Unix()+3, 10)), http.StatusOK,
		`href="/Acme/Widget/-/tree/`+e.tip+`"`)
	now := e.get("/Acme/Widget/-/snapshot/" + strconv.FormatInt(e.Clock.Now().Unix(), 10))
	if strings.Contains(now.Body.String(), e.tip) || strings.Contains(now.Body.String(), "feature/x/y") {
		t.Error("the current snapshot still shows discarded refs")
	}
}

// The bundle of a past moment clones to exactly the ref map of that moment.
func TestBundleDownload(t *testing.T) {
	e := newEnv(t, Options{})
	before := e.rewrite()
	want, _, err := e.Repo(1).RefsAt(context.Background(), before)
	if err != nil {
		t.Fatal(err)
	}

	w := e.get("/Acme/Widget/-/bundle?at=" + url.QueryEscape(before.Format(time.RFC3339)))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/octet-stream" ||
		w.Header().Get("Content-Disposition") != "attachment; filename=Acme-Widget-20260101T000010Z.bundle" {
		t.Fatalf("bundle: %d %v", w.Code, w.Header())
	}
	if !strings.HasPrefix(w.Body.String(), "# v2 git bundle\n") {
		t.Fatalf("not a bundle: %q", w.Body.String()[:40])
	}
	dir := t.TempDir()
	bundle := filepath.Join(dir, "at.bundle")
	if err := os.WriteFile(bundle, w.Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(dir, "clone.git")
	ctx := context.Background()
	if _, err := e.Git.Run(ctx, gitx.Cmd{Args: []string{"clone", "--quiet", "--mirror", bundle, clone}}); err != nil {
		t.Fatal(err)
	}
	res, err := e.Git.Run(ctx, gitx.Cmd{Dir: clone, Args: []string{"for-each-ref", "--format=%(objectname) %(refname)"}})
	if err != nil {
		t.Fatal(err)
	}
	var wantRefs strings.Builder
	for _, name := range want.Names() {
		fmt.Fprintf(&wantRefs, "%s %s\n", want.Refs[name], name)
	}
	if string(res.Stdout) != wantRefs.String() {
		t.Errorf("cloned bundle has refs:\n%s\nwant:\n%s", res.Stdout, wantRefs.String())
	}
	head, err := e.Git.Run(ctx, gitx.Cmd{Dir: clone, Args: []string{"symbolic-ref", "HEAD"}})
	if err != nil || strings.TrimSpace(string(head.Stdout)) != want.Head {
		t.Errorf("cloned bundle HEAD = %q, %v; want %q", head.Stdout, err, want.Head)
	}
}

// Bundles pack a whole repository each, so only a few are made at once.
func TestBundleConcurrencyLimit(t *testing.T) {
	e := newEnv(t, Options{})
	for range maxConcurrentBundles {
		e.h.bundles <- struct{}{}
	}
	target := "/Acme/Widget/-/bundle?at=2030-01-01T00:00:00Z"
	w := e.get(target)
	wantPage(t, "busy", w, http.StatusServiceUnavailable, "Too many bundles")
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	<-e.h.bundles
	if w := e.get(target); w.Code != http.StatusOK || len(e.h.bundles) != maxConcurrentBundles-1 {
		t.Errorf("with a free slot: %d, %d slots taken", w.Code, len(e.h.bundles))
	}
}

// Once retention has removed discarded history, the timeline says so and
// stops offering what is gone.
func TestExpiredSnapshots(t *testing.T) {
	e := newEnv(t, Options{})
	before := e.rewrite()
	ts := strconv.FormatInt(before.Unix(), 10)
	if _, err := e.Repo(1).ExpireArchive(context.Background(), e.Clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	w := e.get("/Acme/Widget/-/history")
	wantPage(t, "history", w, http.StatusOK, "status-expired", "past the retention window and is gone")
	if strings.Contains(w.Body.String(), "git fetch") {
		t.Error("the timeline still offers to fetch an expired archive ref")
	}
	w = e.get("/Acme/Widget/-/snapshot/" + ts)
	wantPage(t, "snapshot", w, http.StatusOK, "This snapshot is expired")
	if strings.Contains(w.Body.String(), "/-/bundle") {
		t.Error("an expired snapshot offers a bundle")
	}
	w = e.get("/Acme/Widget/-/bundle?at=" + url.QueryEscape(before.Format(time.RFC3339)))
	wantPage(t, "bundle", w, http.StatusGone, "Snapshot expired")
	wantPage(t, "expired commit", e.get("/Acme/Widget/-/commit/"+e.tip), http.StatusNotFound)
	// The present is untouched.
	wantPage(t, "summary", e.get("/Acme/Widget"), http.StatusOK, "rewritten")
}
