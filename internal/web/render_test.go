package web

import (
	"context"
	"fmt"
	"html/template"
	"iter"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/lexers"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

// hostileReadmes are inputs shaped to exhaust a markdown renderer: nesting
// that has made parsers quadratic, tables whose missing cells render to
// gigabytes at 64 KiB, and long references used many times over.
var hostileReadmes = map[string]string{
	"quote run":       strings.Repeat(">", 60<<10),
	"spaced quotes":   strings.Repeat("> ", 30<<10),
	"unclosed links":  strings.Repeat("[a](", 15<<10),
	"open brackets":   strings.Repeat("[", 60<<10),
	"nested lists":    strings.Repeat("- ", 30<<10) + "x",
	"over the cap":    strings.Repeat("plain words. ", maxMarkdown/13+10),
	"quotes, wrapped": strings.Repeat(strings.Repeat(">", 40)+" x\n", 1000),
	"padded table":    paddedTable("", 1000, 100),
	"in a quote":      paddedTable("> ", 1000, 100),
	"many tables":     strings.Repeat(paddedTable("", 100, 100)+"\n", 10),
	// U+00A0 is blank to Unicode but text to the parser: the paragraph goes on.
	"no-break spaces": strings.Repeat(strings.Repeat("[", 20)+"\n\u00a0\n", 10),
	"reused link":     "[a]: http://e/" + strings.Repeat("x", 30000) + "\n\n" + strings.Repeat("[a]", 10000),
	"reused image":    "[a]: " + strings.Repeat("x", 30000) + "\n\n" + strings.Repeat("![a]", 8000),
	"reused title":    "[a]: b\n  '" + strings.Repeat("x\n", 15000) + "'\n\n" + strings.Repeat("[a] ", 8000),
	"reused refusal":  "[a]: data:" + strings.Repeat("x", 30000) + "\n\n" + strings.Repeat("[a] ", 8000),
}

// A README built to exhaust the parser or the renderer is refused before it
// gets there, shown as text, and counted. The handler has no render budget
// and every slot is free, so the only fallback left is a refusal: a document
// that got past the limits would arrive as markdown.
func TestHostileReadmeIsShownAsText(t *testing.T) {
	e := newEnv(t, Options{RenderBudget: -1})
	branch := 0
	for name, src := range hostileReadmes {
		branch++
		rev := fmt.Sprintf("hostile%d", branch)
		fixture.CommitFiles(e.up, rev, name, map[string]string{"README.md": src + "\n<script>alert(1)</script>\n"})
		e.Sync(1, e.up)
		before := testutil.ToFloat64(e.h.metrics.RenderFallbacks.WithLabelValues(renderMarkdownKind))
		w := e.get("/Acme/Widget/-/tree/" + rev)
		wantPage(t, name, w, http.StatusOK, `<pre class="plain">`, "&lt;script&gt;alert(1)&lt;/script&gt;")
		if strings.Contains(w.Body.String(), `class="markdown"`) {
			t.Errorf("%s: rendered as markdown", name)
		}
		if got := testutil.ToFloat64(e.h.metrics.RenderFallbacks.WithLabelValues(renderMarkdownKind)); got != before+1 {
			t.Errorf("%s: fallback counter went from %v to %v", name, before, got)
		}
	}
}

// The pool is what bounds a render the screen did not catch: the request
// stops waiting at the budget, and the job keeps its slot until it really
// ends, so at most maxConcurrentRenders of them burn CPU at any time. The
// jobs here block until released, so the budget always runs out first,
// whatever the machine is doing.
func TestRenderPoolBoundsLatencyAndConcurrency(t *testing.T) {
	fallbacks := 0
	p := newRenderPool(time.Millisecond, func(string) { fallbacks++ })
	block := make(chan struct{})
	told := make(chan (<-chan struct{}), maxConcurrentRenders)
	slow := func(abandoned <-chan struct{}) template.HTML { told <- abandoned; <-block; return "late" }

	for i := range maxConcurrentRenders {
		// Returning at all is the bound on latency: the job is still blocked.
		if out, ok := p.run(context.Background(), renderMarkdownKind, slow); ok || out != "" {
			t.Fatalf("slow render %d returned %q", i, out)
		}
		<-(<-told) // and it was told that nobody waits for it
	}
	if len(p.slots) != maxConcurrentRenders || fallbacks != maxConcurrentRenders {
		t.Fatalf("slots held %d, fallbacks %d", len(p.slots), fallbacks)
	}
	// Every slot is burning: the next render is not even started.
	ran := false
	if _, ok := p.run(context.Background(), renderMarkdownKind, func(<-chan struct{}) template.HTML { ran = true; return "x" }); ok || ran {
		t.Fatal("a render ran beyond the concurrency bound")
	}
	close(block)
	for range maxConcurrentRenders { // the overrunning jobs end and free their slots
		p.slots <- struct{}{}
	}
	for range maxConcurrentRenders {
		<-p.slots
	}

	// Without a budget a render is waited for, and is not told to stop.
	patient := newRenderPool(-1, func(kind string) { t.Errorf("fallback of %s without a budget", kind) })
	out, ok := patient.run(context.Background(), renderMarkdownKind, func(abandoned <-chan struct{}) template.HTML {
		select {
		case <-abandoned:
			return "abandoned"
		default:
			return "ok"
		}
	})
	if !ok || out != "ok" {
		t.Fatalf("render without a budget: %q %v", out, ok)
	}

	// A request that ends stops waiting too, budget or none.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	ended := 0
	leaving := newRenderPool(-1, func(string) { ended++ })
	stopped := make(chan struct{})
	if _, ok := leaving.run(gone, renderHighlightKind, func(abandoned <-chan struct{}) template.HTML {
		<-abandoned
		close(stopped)
		return ""
	}); ok || ended != 1 {
		t.Fatalf("a render outlived its request (ok %v, fallbacks %d)", ok, ended)
	}
	<-stopped
}

func TestRenderCache(t *testing.T) {
	e := newEnv(t, Options{})
	first := e.get("/Acme/Widget")
	wantPage(t, "first", first, http.StatusOK, "<h1>Widget</h1>")
	if len(e.h.renders.cache) != 1 {
		t.Fatalf("%d cache entries after one README", len(e.h.renders.cache))
	}
	// With every render slot taken the page still shows the rendering.
	for range maxConcurrentRenders {
		e.h.renders.slots <- struct{}{}
	}
	wantPage(t, "cached", e.get("/Acme/Widget"), http.StatusOK, "<h1>Widget</h1>")
	// Another directory's README is another entry, and with no slot it is
	// shown as text. Links differ by location, so the key includes it.
	wantPage(t, "uncached", e.get("/Acme/Widget/-/tree/"+e.tip), http.StatusOK, `<pre class="plain"># Widget`)

	p := newRenderPool(-1, func(string) {})
	big := template.HTML(strings.Repeat("x", renderCacheBytes/16))
	for i := range renderCacheEntries + 40 {
		p.store(fmt.Sprint(i), "small")
	}
	if len(p.cache) != renderCacheEntries || p.order.Len() != renderCacheEntries {
		t.Fatalf("cache holds %d entries", len(p.cache))
	}
	if _, ok := p.cached("0"); ok {
		t.Error("the oldest entry was not evicted")
	}
	for i := range 40 {
		p.store(fmt.Sprint("big", i), big)
	}
	if p.bytes > renderCacheBytes {
		t.Fatalf("cache holds %d bytes", p.bytes)
	}
	p.store("huge", template.HTML(strings.Repeat("x", renderCacheBytes)))
	if _, ok := p.cached("huge"); ok {
		t.Error("an entry larger than the cache's share was stored")
	}
}

// A file page is never much larger than the file: content that is mostly
// line breaks is printed in one block instead of a row of markup per line.
func TestBlobPageDoesNotAmplify(t *testing.T) {
	e := newEnv(t, Options{})
	files := map[string]string{
		"newlines.txt": strings.Repeat("\n", maxBlobShown),
		"newlines.go":  strings.Repeat("\n", maxHighlight),
		"short.go":     strings.Repeat("x\n", 60<<10),
		"many.txt":     strings.Repeat("a line of ordinary length here\n", maxNumberedLines+100),
		"braces.c":     strings.Repeat("{\n}\n", 40<<10),
	}
	fixture.CommitFiles(e.up, "amp", "amplifiers", files)
	e.Sync(1, e.up)
	for name, content := range files {
		w := e.get("/Acme/Widget/-/blob/amp/" + name)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", name, w.Code)
		}
		if limit := 2*len(content) + 64<<10; w.Body.Len() > limit {
			t.Errorf("%s: %d bytes of file became %d bytes of page", name, len(content), w.Body.Len())
		}
		if strings.Contains(w.Body.String(), `class="lnt"`) {
			t.Errorf("%s: printed with per-line markup", name)
		}
	}
	// Ordinary source still gets numbers, and stays within a small multiple.
	src := strings.Repeat("func f() int { return 1 } // a line\n", 3000)
	fixture.CommitFiles(e.up, "amp2", "ordinary", map[string]string{"ordinary.go": src})
	e.Sync(1, e.up)
	w := e.get("/Acme/Widget/-/blob/amp2/ordinary.go")
	if !strings.Contains(w.Body.String(), `id="L3000"`) || w.Body.Len() > 16*len(src) {
		t.Errorf("ordinary source: %d bytes became %d", len(src), w.Body.Len())
	}
}

// Highlighting runs in the render pool: with no slot, or past the budget,
// the file is printed plain with numbers and the fallback is counted.
func TestHighlightFallsBack(t *testing.T) {
	e := newEnv(t, Options{RenderBudget: time.Millisecond})
	// A highlighter that does not start until its page has given up on it:
	// the budget runs out every time, not only on a slow machine.
	released := make(chan struct{}, 1)
	e.h.highlight = func(lexer chroma.Lexer, source string, stop <-chan struct{}) (template.HTML, bool) {
		<-stop
		out, ok := format(lexer, source, stop)
		if ok || out != "" {
			t.Errorf("a stopped highlighter still printed %d bytes", len(out))
		}
		released <- struct{}{}
		return out, ok
	}
	for range maxConcurrentRenders {
		e.h.renders.slots <- struct{}{}
	}
	w := e.get("/Acme/Widget/-/blob/main/src/main.go")
	wantPage(t, "no slot", w, http.StatusOK, "package main", `id="L1"`)
	if strings.Contains(w.Body.String(), `class="kn"`) {
		t.Error("highlighted without a render slot")
	}
	if n := testutil.ToFloat64(e.h.metrics.RenderFallbacks.WithLabelValues(renderHighlightKind)); n != 1 {
		t.Errorf("highlight fallbacks = %v", n)
	}
	for range maxConcurrentRenders {
		<-e.h.renders.slots
	}
	// A lexer out of time yields nothing, and the page prints plain.
	w = e.get("/Acme/Widget/-/blob/main/src/main.go")
	wantPage(t, "over budget", w, http.StatusOK, "package main", `id="L1"`)
	if strings.Contains(w.Body.String(), `class="kn"`) {
		t.Error("a lexer past its budget was not replaced by plain text")
	}
	if n := testutil.ToFloat64(e.h.metrics.RenderFallbacks.WithLabelValues(renderHighlightKind)); n != 2 {
		t.Errorf("highlight fallbacks = %v after the budget ran out", n)
	}
	<-released
}

// The budget is the handler's own, fixed when it is built: the 2 seconds
// docs/spec/07-http.md promises unless the options say otherwise.
func TestRenderBudgetIsPerHandler(t *testing.T) {
	e := newEnv(t, Options{})
	for opt, want := range map[time.Duration]time.Duration{0: 2 * time.Second, -1: -1, time.Minute: time.Minute} {
		h, err := New(Options{PublicURL: testPublicURL, State: e.State, Mirror: e.Mirror, RenderBudget: opt})
		if err != nil {
			t.Fatal(err)
		}
		if h.renders.budget != want {
			t.Errorf("RenderBudget %v: the pool waits %v, want %v", opt, h.renders.budget, want)
		}
	}
}

// With time to spare the same file is highlighted, and a highlighter that
// is not stopped prints every token.
func TestHighlightWithinBudget(t *testing.T) {
	e := newEnv(t, Options{})
	w := e.get("/Acme/Widget/-/blob/main/src/main.go")
	wantPage(t, "highlighted", w, http.StatusOK, `class="kn"`, `id="L1"`)
	if n := testutil.ToFloat64(e.h.metrics.RenderFallbacks.WithLabelValues(renderHighlightKind)); n != 0 {
		t.Errorf("highlight fallbacks = %v", n)
	}
	never := make(chan struct{})
	out, ok := format(lexers.Get("go"), "package main // x\n", never)
	if !ok || !strings.Contains(string(out), `class="kn"`) {
		t.Errorf("format with an open stop channel: %v %q", ok, out)
	}
	// The stylesheet has a rule for each class written ("cl" is a bare wrapper).
	css, err := highlightCSS()
	for _, m := range regexp.MustCompile(`class="(\w+)"`).FindAllStringSubmatch(string(out), -1) {
		if err != nil || m[1] != "cl" && !strings.Contains(string(css), "."+m[1]+" {") {
			t.Errorf("no style for class %q (%v)", m[1], err)
		}
	}
	close(never)
	if out, ok := format(lexers.Get("go"), "package main\n", never); ok || out != "" {
		t.Errorf("format after stop: %v %q", ok, out)
	}
}

// A lexer is stopped at the token during which its page gave up, merged or
// not, and one whose expression runs away is cut off: both print nothing.
func TestFormatStopsMidway(t *testing.T) {
	var stop chan struct{}
	matched := 0
	count := chroma.EmitterFunc(func(groups []string, _ *chroma.LexerState) iter.Seq[chroma.Token] {
		if matched++; matched == 3 {
			close(stop)
		}
		return chroma.Literator(chroma.Token{Type: chroma.Text, Value: groups[0]})
	})
	lexer := func(pattern string, emit chroma.Emitter) chroma.Lexer {
		return chroma.MustNewLexer(&chroma.Config{Name: "test"}, func() chroma.Rules {
			return chroma.Rules{"root": {{Pattern: pattern, Type: emit}}}
		})
	}
	// The library reads a template's language to the end before its first
	// token, then its root through a coroutine.
	for name, l := range map[string]chroma.Lexer{
		"plain":             lexer(`x`, count),
		"template language": chroma.DelegatingLexer(lexers.Fallback, lexer(`x`, count)),
		"template root":     chroma.DelegatingLexer(lexer(`x`, count), lexer(`x`, chroma.Other)),
	} {
		stop, matched = make(chan struct{}), 0
		if out, ok := format(l, "-"+strings.Repeat("x", 100), stop); ok || out != "" || matched != 3 {
			t.Errorf("%s stopped at match 3: %v %q after %d matches", name, ok, out, matched)
		}
	}
	if out, ok := format(lexer(`x`, chroma.Comment), "xx", nil); !ok || !strings.Contains(string(out), ">xx<") {
		t.Errorf("like tokens were not merged: %v %q", ok, out)
	}
	if out, ok := format(lexer(`(x+x+)+y`, chroma.Text), strings.Repeat("x", 100), nil); ok || out != "" || chroma.MatchTimeout != maxMatch {
		t.Errorf("runaway expression, cut off after %v: %v %q", chroma.MatchTimeout, ok, out)
	}
}

// Requests that run git wait briefly for a slot and are then turned away;
// downloads are counted apart, and pages without git are not counted.
func TestPageSlots(t *testing.T) {
	e := newEnv(t, Options{})
	e.h.pageWait = 0
	for range maxConcurrentPages {
		e.h.pageSlots <- struct{}{}
	}
	for _, target := range []string{"/Acme/Widget", "/Acme/Widget/-/tree/main", "/Acme/Widget/-/commit/" + e.tip, "/Acme/Widget/-/history"} {
		w := e.get(target)
		wantPage(t, target, w, http.StatusServiceUnavailable, "busy")
		if w.Header().Get("Retry-After") == "" {
			t.Errorf("%s: no Retry-After", target)
		}
	}
	wantPage(t, "list", e.get("/"), http.StatusOK, "Acme/Widget")
	wantPage(t, "raw", e.get("/Acme/Widget/-/raw/main/src/main.go"), http.StatusOK, "package main")
	for range maxConcurrentDownloads {
		e.h.downloads <- struct{}{}
	}
	wantPage(t, "raw busy", e.get("/Acme/Widget/-/raw/main/src/main.go"), http.StatusServiceUnavailable)
	<-e.h.pageSlots
	wantPage(t, "tree with a slot", e.get("/Acme/Widget/-/tree/main"), http.StatusOK, "README.md")
	if len(e.h.pageSlots) != maxConcurrentPages-1 || len(e.h.downloads) != maxConcurrentDownloads {
		t.Errorf("slots leaked: %d pages, %d downloads", len(e.h.pageSlots), len(e.h.downloads))
	}
	// A request whose client is gone gives up the wait without an answer.
	e.h.pageSlots <- struct{}{}
	e.h.pageWait = time.Hour
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequestWithContext(gone, http.MethodGet, "/Acme/Widget/-/tree/main", nil))
	if rec.Body.Len() != 0 {
		t.Errorf("answered a client that is gone: %q", rec.Body.String())
	}
}

// deadlineWriter records the write deadlines a handler sets.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

// Downloads renew a write deadline with every write, so a client that
// stops reading ends the transfer (and frees its slot and its git child).
func TestDownloadsRenewWriteDeadline(t *testing.T) {
	e := newEnv(t, Options{})
	big := strings.Repeat("0123456789abcdef", 8<<10)
	fixture.CommitFiles(e.up, "dl", "download", map[string]string{"big.txt": big})
	e.Sync(1, e.up)
	for _, target := range []string{"/Acme/Widget/-/raw/dl/big.txt", "/Acme/Widget/-/bundle?at=2030-01-01T00:00:00Z"} {
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		e.h.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil))
		if w.Code != http.StatusOK || len(w.deadlines) == 0 {
			t.Fatalf("%s: status %d, %d write deadlines", target, w.Code, len(w.deadlines))
		}
		for _, d := range w.deadlines {
			if d.Before(before.Add(writeStallTimeout)) || d.After(time.Now().Add(writeStallTimeout)) {
				t.Errorf("%s: deadline %v from the write, want %v", target, d.Sub(before), writeStallTimeout)
			}
		}
	}
}
