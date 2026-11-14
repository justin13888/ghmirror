package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

// specCSP is the policy docs/spec/07-http.md promises, spelled out: the
// tests must not follow the constant if it is ever loosened.
const specCSP = "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'"

// TestMain lets the test binary double as the askpass helper the sync
// engine hands upstream credentials through.
func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

const (
	testPublicURL = "https://mirror.example"
	// Names a hostile upstream could choose. None may reach a page as
	// markup, whatever part of it they end up in.
	hostileFile   = `<script>alert(1);<b>.txt`
	hostileBranch = `"><script>alert(2)<b>`
	hostileMsg    = `<script>alert(3)</script> & <img src=x onerror=alert(4)>`
	hostileViewer = `<b onmouseover=alert(5)>Mallory</b>`
)

const readme = `# Widget

Plain *text*, a [relative link](docs/guide.md), an ![image](image.png).

<script>alert("raw html")</script>
<div onclick="alert(6)">raw block</div>

[click me](javascript:alert(7)) [data](data:text/html;base64,PHNjcmlwdD4=)
![remote](https://evil.example/track.png) ![bad](javascript:alert(8))
[escape](../../../../etc/passwd) <https://example.com/auto> www.example.org

| a | b |
|:--|--:|
| 1 | 2 |
`

type env struct {
	*fixture.Env
	t  *testing.T
	up *fakeupstream.Repo
	h  *Handler
	// first, tip are commits on main; side is the tip of feature/x/y.
	first, tip, side string
}

// widgetFiles is the tree of main in the test repository.
func widgetFiles() map[string]string {
	return map[string]string{
		"README.md":       readme,
		"src/main.go":     "package main\n\nfunc main() { println(\"<hi>\") }\n",
		"docs/guide.md":   "# Guide\n",
		"docs/README":     "plain <b>readme</b>\n",
		"bin/data.bin":    "\x00\x01\x02binary\x00",
		"image.png":       "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR",
		"evil.svg":        `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(9)</script></svg>`,
		"page.html":       "<html><script>alert(10)</script></html>\n",
		hostileFile:       "hostile name\n",
		"-dash.txt":       "leading dash\n",
		"sp ace/ü ñ.txt":  "unicode\n",
		"link@":           "src/main.go",
		"latin1.txt":      "ol\xe9\n",
		"feature/note.md": "a directory named like a branch prefix\n",
	}
}

// newEnv mirrors "Acme/Widget" (ID 1): two commits on main, a branch whose
// name has slashes, one with a hostile name, an annotated tag.
func newEnv(t *testing.T, opts Options) *env {
	t.Helper()
	t.Parallel()
	e := &env{Env: fixture.New(t), t: t}
	e.up = e.Add(1, "Acme/Widget")
	e.first = fixture.CommitFiles(e.up, "main", "first", map[string]string{"old.txt": "old\n"})
	e.tip = fixture.CommitFiles(e.up, "main", hostileMsg+"\n\nbody <i>line</i>", widgetFiles())
	e.side = fixture.CommitFiles(e.up, "feature/x/y", "side", map[string]string{"z/file.txt": "on the branch\n"})
	e.up.SetRef("refs/heads/"+hostileBranch, e.first)
	e.up.AnnotatedTag("v1.0", e.first, "release")
	e.Sync(1, e.up)
	e.h = e.handler(opts)
	return e
}

func (e *env) handler(opts Options) *Handler {
	e.t.Helper()
	opts.PublicURL, opts.State, opts.Mirror, opts.Clock = testPublicURL, e.State, e.Mirror, e.Clock
	if opts.RenderBudget == 0 {
		// A test that expects rendered output must get it however slow the
		// machine is; the ones about the budget set their own.
		opts.RenderBudget = -1
	}
	if opts.Viewer == nil {
		opts.Viewer = func(*http.Request) (Viewer, bool) {
			return Viewer{Name: hostileViewer, LogoutToken: "tok<en"}, true
		}
	}
	h, err := New(opts)
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

// get requests a path and checks what every response must satisfy.
func (e *env) get(target string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.do(http.MethodGet, target)
}

func (e *env) do(method, target string) *httptest.ResponseRecorder {
	e.t.Helper()
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), method, target, nil))
	checkResponse(e.t, target, w)
	return w
}

// markupProbes must never appear in a page: each is a piece of hostile
// input in the form it would have if it had not been escaped.
var markupProbes = []string{
	"<script", "<img src=x", "<b>.txt", "<b>Mallory", "onmouseover=alert(5)>", "<i>line",
	"<div onclick", `href="javascript:`, `src="javascript:`, `href="data:`,
	`src="https://evil.example`, ` style="`, "<b>readme", `tok<en`,
}

func checkResponse(t *testing.T, target string, w *httptest.ResponseRecorder) {
	t.Helper()
	header := w.Header()
	if header.Get("Content-Security-Policy") != specCSP ||
		header.Get("X-Content-Type-Options") != "nosniff" || header.Get("Referrer-Policy") != "same-origin" {
		t.Errorf("%s: security headers missing: %v", target, header)
	}
	if !strings.Contains(header.Get("Cache-Control"), "no-store") {
		t.Errorf("%s: Cache-Control = %q", target, header.Get("Cache-Control"))
	}
	if !strings.HasPrefix(header.Get("Content-Type"), "text/html") {
		return
	}
	body := w.Body.String()
	for _, probe := range markupProbes {
		if strings.Contains(body, probe) {
			t.Errorf("%s: page contains unescaped %q", target, probe)
		}
	}
}

// wantPage asserts the status and that the body has every fragment.
func wantPage(t *testing.T, target string, w *httptest.ResponseRecorder, status int, fragments ...string) {
	t.Helper()
	if w.Code != status {
		t.Errorf("%s: status %d, want %d", target, w.Code, status)
	}
	body := w.Body.String()
	for _, f := range fragments {
		if !strings.Contains(body, f) {
			t.Errorf("%s: body lacks %q", target, f)
		}
	}
}

// stubStatus is the scheduler as the status page sees it.
type stubStatus struct {
	status SyncStatus
	err    error
}

func (s stubStatus) SyncStatus(context.Context) (SyncStatus, error) { return s.status, s.err }
