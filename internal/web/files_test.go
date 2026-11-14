package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

func TestBlobPage(t *testing.T) {
	e := newEnv(t, Options{})
	w := e.get("/Acme/Widget/-/blob/main/src/main.go")
	wantPage(t, "blob", w, http.StatusOK,
		`class="chroma"`, `id="L3"`, `href="#L3"`, "&lt;hi&gt;", `href="/Acme/Widget/-/raw/main/src/main.go"`,
		`<a href="/Acme/Widget/-/tree/main/src">src</a>`, "main.go")
	// Highlighted: the keyword carries a token class.
	if !strings.Contains(w.Body.String(), `<span class="kn">package</span>`) {
		t.Errorf("Go source is not highlighted:\n%s", w.Body.String())
	}

	// Repository content that is HTML or SVG is shown as source, never run.
	wantPage(t, "html blob", e.get("/Acme/Widget/-/blob/main/page.html"), http.StatusOK, "alert", "&lt;")
	wantPage(t, "svg blob", e.get("/Acme/Widget/-/blob/main/evil.svg"), http.StatusOK, "alert", "&lt;")
	wantPage(t, "hostile name", e.get("/Acme/Widget/-/blob/main/"+url.PathEscape(hostileFile)), http.StatusOK,
		"hostile name", "&lt;script&gt;alert(1);&lt;b&gt;.txt")
	wantPage(t, "dash name", e.get("/Acme/Widget/-/blob/main/-dash.txt"), http.StatusOK, "leading dash")
	wantPage(t, "unicode name", e.get("/Acme/Widget/-/blob/main/"+url.PathEscape("sp ace")+"/"+url.PathEscape("ü ñ.txt")),
		http.StatusOK, "unicode")
	wantPage(t, "binary", e.get("/Acme/Widget/-/blob/main/bin/data.bin"), http.StatusOK, "binary file", "Raw")
	wantPage(t, "not utf-8", e.get("/Acme/Widget/-/blob/main/latin1.txt"), http.StatusOK, "binary file")
	wantPage(t, "symlink", e.get("/Acme/Widget/-/blob/main/link"), http.StatusOK, "Symbolic link to <code>src/main.go</code>")
	wantPage(t, "on a slashed ref", e.get("/Acme/Widget/-/blob/feature/x/y/z/file.txt"), http.StatusOK, "on the branch")
	wantPage(t, "by sha", e.get("/Acme/Widget/-/blob/"+e.first+"/old.txt"), http.StatusOK, "old")
}

// Files past the caps are not printed, and big-but-printable ones are
// printed plain.
func TestBlobCaps(t *testing.T) {
	e := newEnv(t, Options{})
	fixture.CommitFiles(e.up, "big", "big files", map[string]string{
		"huge.txt":  strings.Repeat("0123456789abcdef\n", maxBlobShown/17+10),
		"large.go":  "package large\n" + strings.Repeat("// filler line of a comment\n", maxHighlight/28+10),
		"small.go":  "package small\n",
		"README.md": strings.Repeat("too long a readme\n", maxReadme/18+10),
	})
	e.Sync(1, e.up)

	w := e.get("/Acme/Widget/-/blob/big/huge.txt")
	wantPage(t, "huge", w, http.StatusOK, "too large to show", "/-/raw/big/huge.txt")
	if w.Body.Len() > 64<<10 {
		t.Errorf("the page of a huge file is %d bytes", w.Body.Len())
	}
	w = e.get("/Acme/Widget/-/blob/big/large.go")
	wantPage(t, "large", w, http.StatusOK, "filler line", `id="L2"`)
	if strings.Contains(w.Body.String(), `<span class="kn">package</span>`) {
		t.Error("a file over the highlight cap was tokenised")
	}
	wantPage(t, "big readme", e.get("/Acme/Widget/-/tree/big"), http.StatusOK, "README is too large")

	// A lexer that runs out of time falls back to plain text.
	saved := highlightBudget
	highlightBudget = -time.Second
	defer func() { highlightBudget = saved }()
	out := string(highlight("small.go", []byte("package small\n")))
	if strings.Contains(out, `class="kn"`) || !strings.Contains(out, "package small") {
		t.Errorf("fallback output: %s", out)
	}
}

func TestRaw(t *testing.T) {
	e := newEnv(t, Options{})
	for _, tc := range []struct {
		path, contentType, disposition, body string
	}{
		{"src/main.go", "text/plain; charset=utf-8", "inline; filename=main.go", "package main"},
		// HTML and SVG from a repository are text, with nosniff: the
		// browser shows the source.
		{"page.html", "text/plain; charset=utf-8", "inline; filename=page.html", "<script>alert(10)</script>"},
		{"evil.svg", "text/plain; charset=utf-8", "inline; filename=evil.svg", "<svg"},
		{"latin1.txt", "text/plain; charset=utf-8", "inline; filename=latin1.txt", "ol\xe9"},
		{"bin/data.bin", "application/octet-stream", "attachment; filename=data.bin", "\x00\x01\x02binary\x00"},
		{"image.png", "image/png", "inline; filename=image.png", "\x89PNG"},
		{"link", "text/plain; charset=utf-8", "inline; filename=link", "src/main.go"},
	} {
		target := "/Acme/Widget/-/raw/main/" + tc.path
		w := e.get(target)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != tc.contentType ||
			w.Header().Get("Content-Disposition") != tc.disposition || !strings.Contains(w.Body.String(), tc.body) {
			t.Errorf("%s: %d %q %q %q", target, w.Code, w.Header().Get("Content-Type"),
				w.Header().Get("Content-Disposition"), w.Body.String())
		}
		if w.Header().Get("Content-Length") == "" {
			t.Errorf("%s: no Content-Length", target)
		}
	}
	// A hostile file name cannot break out of the header.
	w := e.get("/Acme/Widget/-/raw/main/" + url.PathEscape(hostileFile))
	if d := w.Header().Get("Content-Disposition"); w.Code != http.StatusOK || !strings.HasPrefix(d, "inline; filename=") ||
		strings.ContainsAny(d, "\r\n") {
		t.Errorf("hostile name: %d %q", w.Code, d)
	}

	// A file larger than the sniff window streams whole.
	big := strings.Repeat("line of text\n", 4000)
	fixture.CommitFiles(e.up, "big", "big", map[string]string{
		"big.txt": big, "big.bin": "\x00" + big, "bad\xffname.txt": "not a UTF-8 name\n",
	})
	e.Sync(1, e.up)
	// A name that is not UTF-8 is listed, linked and served byte for byte.
	wantPage(t, "odd name listed", e.get("/Acme/Widget/-/tree/big"), http.StatusOK, `/-/blob/big/bad%FFname.txt"`)
	wantPage(t, "odd name blob", e.get("/Acme/Widget/-/blob/big/bad%FFname.txt"), http.StatusOK, "not a UTF-8 name")
	if w := e.get("/Acme/Widget/-/raw/big/bad%FFname.txt"); w.Code != http.StatusOK || w.Body.String() != "not a UTF-8 name\n" {
		t.Errorf("odd name raw: %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Disposition"))
	}
	if w := e.get("/Acme/Widget/-/raw/big/big.txt"); w.Body.String() != big || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("big text: %d bytes, %q", w.Body.Len(), w.Header().Get("Content-Type"))
	}
	if w := e.get("/Acme/Widget/-/raw/big/big.bin"); w.Body.Len() != len(big)+1 || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("big binary: %d bytes, %q", w.Body.Len(), w.Header().Get("Content-Type"))
	}
}

func TestCommitsAndCommit(t *testing.T) {
	e := newEnv(t, Options{})
	w := e.get("/Acme/Widget/-/commits/main")
	wantPage(t, "commits", w, http.StatusOK, "Commits on <strong>main</strong>",
		"&lt;script&gt;alert(3)&lt;/script&gt;", "first", `href="/Acme/Widget/-/commit/`+e.tip+`"`, "ghmirror")
	if strings.Contains(w.Body.String(), `rel="next"`) {
		t.Error("a pager on a two-commit log")
	}
	wantPage(t, "default rev", e.get("/Acme/Widget/-/commits"), http.StatusOK, "first")
	wantPage(t, "slashed ref", e.get("/Acme/Widget/-/commits/feature/x/y"), http.StatusOK, "side")
	wantPage(t, "by sha", e.get("/Acme/Widget/-/commits/"+e.first), http.StatusOK, "first")
	wantPage(t, "past the end", e.get("/Acme/Widget/-/commits/main?page=7"), http.StatusOK, "No commits on this page", `rel="prev"`)

	w = e.get("/Acme/Widget/-/commit/" + e.tip)
	wantPage(t, "commit", w, http.StatusOK,
		"&lt;script&gt;alert(3)&lt;/script&gt;", "body &lt;i&gt;line&lt;/i&gt;", e.tip,
		`href="/Acme/Widget/-/commit/`+e.first+`"`, `href="/Acme/Widget/-/tree/`+e.tip+`"`,
		`<span class="add">&#43;package main</span>`, `<span class="del">-old</span>`, `<span class="hunk">@@`,
		// The hostile file name appears in the patch header, as text.
		"alert(1);")
	wantPage(t, "root commit", e.get("/Acme/Widget/-/commit/"+e.first), http.StatusOK, `<span class="add">&#43;old</span>`)
	if strings.Contains(e.get("/Acme/Widget/-/commit/"+e.first).Body.String(), "<dt>Parent</dt>") {
		t.Error("a root commit shows a parent")
	}

	// A patch past the cap is cut, and says so.
	huge := fixture.CommitFiles(e.up, "main", "huge", map[string]string{
		"huge.txt": strings.Repeat("a line that is added by this commit\n", maxDiffShown/36*2),
	})
	e.Sync(1, e.up)
	w = e.get("/Acme/Widget/-/commit/" + huge)
	wantPage(t, "huge diff", w, http.StatusOK, "too large to show in full", "&#43;a line that is added")
	if w.Body.Len() > 3*maxDiffShown {
		t.Errorf("the page of a capped diff is %d bytes", w.Body.Len())
	}
}

func TestCommitsPaging(t *testing.T) {
	e := newEnv(t, Options{})
	for range commitsPerPage + 5 {
		e.up.Commit("long", "filler")
	}
	e.Sync(1, e.up)
	w := e.get("/Acme/Widget/-/commits/long")
	wantPage(t, "page 1", w, http.StatusOK, `href="/Acme/Widget/-/commits/long?page=2" rel="next"`)
	if n := strings.Count(w.Body.String(), `class="sha"`); n != commitsPerPage || strings.Contains(w.Body.String(), `rel="prev"`) {
		t.Errorf("page 1 has %d commits", n)
	}
	w = e.get("/Acme/Widget/-/commits/long?page=2")
	wantPage(t, "page 2", w, http.StatusOK, `href="/Acme/Widget/-/commits/long" rel="prev"`)
	if n := strings.Count(w.Body.String(), `class="sha"`); n != 5 || strings.Contains(w.Body.String(), `rel="next"`) {
		t.Errorf("page 2 has %d commits", n)
	}
	for _, bad := range []string{"0", "-3", "x", "99999999999999999999"} {
		wantPage(t, "page="+bad, e.get("/Acme/Widget/-/commits/long?page="+bad), http.StatusOK)
	}
}
