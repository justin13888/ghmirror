package web

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/chroma/v3/styles"

	"github.com/justin13888/ghmirror/internal/state"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		path string
		want Route
	}{
		{"/", Route{Kind: KindList}},
		{"/-/status", Route{Kind: KindStatus}},
		{"/-/storage", Route{Kind: KindStorage}},
		{"/-/storage/acme", Route{Kind: KindStorageOrg, Org: "acme"}},
		{"/-/storage/", Route{}}, {"/-/storage/acme/x", Route{}},
		{"/acme/widget/-/storage", Route{Kind: KindStorageRepo, Repo: "acme/widget"}},
		{"/acme/widget/-/storage/x", Route{}},
		{"/acme/widget", Route{Kind: KindRepo, Repo: "acme/widget"}},
		{"/acme/widget~7", Route{Kind: KindRepo, Repo: "acme/widget~7"}},
		{"/acme/widget/-/tree", Route{Kind: KindTree, Repo: "acme/widget"}},
		{"/acme/widget/-/tree/feature/x/y/dir", Route{Kind: KindTree, Repo: "acme/widget", Rest: "feature/x/y/dir"}},
		{"/acme/widget/-/blob/main/a b.txt", Route{Kind: KindBlob, Repo: "acme/widget", Rest: "main/a b.txt"}},
		{"/acme/widget/-/raw/main/x", Route{Kind: KindRaw, Repo: "acme/widget", Rest: "main/x"}},
		{"/acme/widget/-/commits/main", Route{Kind: KindCommits, Repo: "acme/widget", Rest: "main"}},
		{"/acme/widget/-/commit/abc", Route{Kind: KindCommit, Repo: "acme/widget", Rest: "abc"}},
		{"/acme/widget/-/refs", Route{Kind: KindRefs, Repo: "acme/widget"}},
		{"/acme/widget/-/history", Route{Kind: KindHistory, Repo: "acme/widget"}},
		{"/acme/widget/-/snapshot/12", Route{Kind: KindSnapshot, Repo: "acme/widget", Rest: "12"}},
		{"/acme/widget/-/bundle", Route{Kind: KindBundle, Repo: "acme/widget"}},
		// A repository or branch named like a route keyword is no problem.
		{"/tree/blob/-/tree/tree/blob", Route{Kind: KindTree, Repo: "tree/blob", Rest: "tree/blob"}},
		{"", Route{}}, {"acme/widget", Route{}}, {"/acme", Route{}}, {"/acme/", Route{}}, {"//widget", Route{}},
		{"/-/x", Route{}}, {"/-/status/", Route{}}, {"/acme/widget/", Route{}}, {"/acme/widget/tree/main", Route{}},
		{"/acme/widget/-", Route{}}, {"/acme/widget/-/", Route{}}, {"/acme/widget/-/unknown", Route{}},
		{"/acme/widget/-/refs/", Route{}}, {"/acme/widget/-/commit", Route{}}, {"/acme/widget/-/commit/a/b", Route{}},
		{"/acme/widget/-/snapshot/", Route{}}, {"/acme/widget/-/bundle/x", Route{}},
	} {
		if got := Parse(tc.path); got != tc.want {
			t.Errorf("Parse(%q) = %+v, want %+v", tc.path, got, tc.want)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{"/", "/-/status", "/a/b", "/a/b/-/tree/main/x", "/a/b/-/commit/x", "/-/storage/a", "//", "/a/b/-/"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		r := Parse(p)
		if r.Template() == "" {
			t.Fatalf("Parse(%q) has no template", p)
		}
		switch r.Kind {
		case KindNotFound, KindList, KindStatus, KindStorage, KindStorageOrg:
			if r.Repo != "" || r.Rest != "" || (r.Kind == KindStorageOrg) != (r.Org != "") {
				t.Fatalf("Parse(%q) = %+v", p, r)
			}
			return
		}
		owner, name, ok := strings.Cut(r.Repo, "/")
		if !ok || owner == "" || name == "" || strings.Contains(name, "/") || !strings.HasPrefix(p, "/"+r.Repo) {
			t.Fatalf("Parse(%q) = %+v", p, r)
		}
		if !strings.HasSuffix(p, r.Rest) {
			t.Fatalf("Parse(%q): rest %q is not the end of the path", p, r.Rest)
		}
	})
}

func TestLinksEscape(t *testing.T) {
	l := newLinks(state.Repo{ID: 9, FullName: "Acme/Wid get"}, true)
	for got, want := range map[string]string{
		l.Home():                           "/Acme/Wid%20get~9",
		l.Tree("feature/x", "a b/c#d?e%f"): "/Acme/Wid%20get~9/-/tree/feature/x/a%20b/c%23d%3Fe%25f",
		l.Blob(`"><script>`, "x"):          "/Acme/Wid%20get~9/-/blob/%22%3E%3Cscript%3E/x",
		l.Raw("main", ""):                  "/Acme/Wid%20get~9/-/raw/main",
		l.Commits(""):                      "/Acme/Wid%20get~9/-/commits/",
		l.Snapshot(time.Unix(42, 0)):       "/Acme/Wid%20get~9/-/snapshot/42",
		l.Bundle(time.Unix(0, 0)):          "/Acme/Wid%20get~9/-/bundle?at=1970-01-01T00%3A00%3A00Z",
		l.Clone("https://m.example"):       "https://m.example/Acme/Wid%20get~9.git",
		paged("/x", 1):                     "/x",
		paged("/x", 3):                     "/x?page=3",
		newLinks(state.Repo{ID: 9, FullName: "a/b", Status: state.StatusExpired}, false).Home(): "/a/b~9",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestSmallHelpers(t *testing.T) {
	for in, want := range map[string]string{
		"refs/heads/main": "refs/heads/main", "": "''", "a b": "'a b'", "a;reboot": "'a;reboot'",
		"$(id)": "'$(id)'", "it's": `'it'\''s'`, "https://m.example/a/b~1.git": "https://m.example/a/b~1.git",
		"a\nb": "'a\nb'", "`x`": "'`x`'", "a&b|c>d": "'a&b|c>d'",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB", 5 << 20: "5.0 MiB", 3 << 30: "3.0 GiB"} {
		if got := humanSize(n); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", n, got, want)
		}
	}
	for d, want := range map[time.Duration]string{
		-time.Second: "abs", 10 * time.Second: "just now", 5 * time.Minute: "5m ago", 3 * time.Hour: "3h ago",
		72 * time.Hour: "3d ago", 400 * 24 * time.Hour: "abs",
	} {
		if got := relTime(d, "abs"); got != want {
			t.Errorf("relTime(%v) = %q, want %q", d, got, want)
		}
	}
	if got := truncate("héllo", 2); got != "h…" {
		t.Errorf("truncate split a rune: %q", got)
	}
	if got := bundleName("../We ird/na;me", time.Unix(0, 0)); got != "We-ird-na-me-19700101T000000Z.bundle" {
		t.Errorf("bundleName = %q", got)
	}
	if shortRef("refs/tags/v1") != "tag v1" || shortRef("refs/heads/a/b") != "a/b" || shortRef("") != "" {
		t.Error("shortRef")
	}
}

func TestParseDiff(t *testing.T) {
	patch := "diff --git a/x b/x\nindex 1..2 100644\n--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@ <b>\n ctx\n-old\n+new <script>\n" +
		"\\ No newline at end of file\ndiff --git \"a/q\\tq\" \"b/q\\tq\"\nnew file mode 100644\n@@ -0,0 +1 @@\n+\xff\n"
	files := parseDiff([]byte(patch))
	if len(files) != 2 || files[0].Name != "a/x b/x" || files[1].Name != `"a/q\tq" "b/q\tq"` {
		t.Fatalf("files = %+v", files)
	}
	var classes []string
	for _, line := range files[0].Lines {
		classes = append(classes, line.Class)
	}
	if got := strings.Join(classes, ","); got != "meta,meta,meta,hunk,ctx,del,add,meta" {
		t.Errorf("classes = %s", got)
	}
	if last := files[1].Lines[len(files[1].Lines)-1]; last.Class != "add" || last.Text != "+�" {
		t.Errorf("invalid UTF-8 line = %+v", last)
	}
	if parseDiff(nil) != nil {
		t.Error("an empty patch has files")
	}
	if stray := parseDiff([]byte("garbage\n")); len(stray) != 1 || stray[0].Lines[0].Class != "meta" {
		t.Errorf("patch without a header = %+v", stray)
	}
}

func TestStatic(t *testing.T) {
	h := Static()
	get := func(method, target, etag string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(context.Background(), method, target, nil)
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		h.ServeHTTP(w, r)
		if w.Header().Get("Content-Security-Policy") != specCSP || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s %s: no security headers", method, target)
		}
		return w
	}
	w := get(http.MethodGet, StylesheetPath, "")
	css := w.Body.String()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/css; charset=utf-8" ||
		!strings.Contains(css, "prefers-color-scheme: dark") || !strings.Contains(css, ".chroma") {
		t.Fatalf("stylesheet: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	// The stylesheet loads nothing from anywhere.
	for _, bad := range []string{"@import", "url(", "expression(", "javascript:"} {
		if strings.Contains(css, bad) {
			t.Errorf("stylesheet contains %q", bad)
		}
	}
	if w := get(http.MethodGet, StylesheetPath, w.Header().Get("ETag")); w.Code != http.StatusNotModified {
		t.Errorf("conditional request: %d", w.Code)
	}
	if w := get(http.MethodPost, StylesheetPath, ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
	for _, target := range []string{"/static/", "/static/other.css", "/static/style.css/..", "/static/../Acme/Widget"} {
		if w := get(http.MethodGet, target, ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
}

// cssRule is one rule as the highlighter writes it: a line of its own, after
// a comment naming the token type.
var cssRule = regexp.MustCompile(`^/\*.*?\*/ (.+?) \{ (.*?);? \}$`)

// declarations is what a highlighting stylesheet sets while the system asks
// for a colour scheme, keyed by selector and property. Of two rules for one
// selector the later wins, as in a browser.
func declarations(t *testing.T, css, scheme string) map[string]string {
	t.Helper()
	set, applies := map[string]string{}, true
	for line := range strings.Lines(css) {
		line = strings.TrimSpace(line)
		if query, ok := strings.CutPrefix(line, "@media "); ok {
			applies = query == "(prefers-color-scheme: "+scheme+") {"
			continue
		}
		if line == "}" {
			applies = true
			continue
		}
		rule := cssRule.FindStringSubmatch(line)
		if rule == nil {
			t.Fatalf("not a rule: %q", line)
		}
		if !applies {
			continue
		}
		for declaration := range strings.SplitSeq(rule[2], "; ") {
			property, value, _ := strings.Cut(declaration, ": ")
			set[rule[1]+" "+property] = value
		}
	}
	return set
}

// Each colour scheme gets its own highlighting style and nothing of the
// other's: a class only the light style colours must not keep that colour on
// the dark background.
func TestHighlightCSSKeepsSchemesApart(t *testing.T) {
	css, err := highlightCSS()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{}
	for scheme, style := range map[string]string{"light": "github", "dark": "github-dark"} {
		var alone bytes.Buffer
		if err := codeFormatter.WriteCSS(&alone, styles.Get(style)); err != nil {
			t.Fatal(err)
		}
		want[scheme] = declarations(t, alone.String(), scheme)
		got := declarations(t, string(css), scheme)
		for key, value := range got {
			if own, ok := want[scheme][key]; !ok || own != value {
				t.Errorf("%s theme: %s is %q, want %q", scheme, key, value, own)
			}
		}
		if !maps.Equal(got, want[scheme]) {
			t.Errorf("%s theme: %d declarations, want the %d of %s", scheme, len(got), len(want[scheme]), style)
		}
	}
	// The styles still differ in the classes they cover, or the above proves
	// nothing.
	const identifier = ".chroma .nx color"
	if _, dark := want["dark"][identifier]; dark || want["light"][identifier] == "" {
		t.Errorf("%s: light %q, dark %q", identifier, want["light"][identifier], want["dark"][identifier])
	}
}

func TestNewRequiresOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New accepted empty options")
	}
}
