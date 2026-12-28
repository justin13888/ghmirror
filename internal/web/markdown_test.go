package web

import (
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/state"
)

func testLinks(dir string) mdLinks {
	return mdLinks{links: newLinks(state.Repo{ID: 1, FullName: "o/r"}, false), rev: "feature/x", dir: dir}
}

func TestResolveLink(t *testing.T) {
	for _, tc := range []struct {
		dest   string
		image  bool
		dir    string
		target string
		remote bool
		ok     bool
	}{
		{dest: "https://example.com/a?b#c", target: "https://example.com/a?b#c", remote: true, ok: true},
		{dest: "HTTP://example.com", target: "HTTP://example.com", remote: true, ok: true},
		{dest: "mailto:a@example.com", target: "mailto:a@example.com", remote: true, ok: true},
		{dest: "//cdn.example/x.png", image: true, target: "https://cdn.example/x.png", remote: true, ok: true},
		{dest: "docs/guide.md", target: "/o/r/-/blob/feature/x/docs/guide.md", ok: true},
		{dest: "guide.md#top", dir: "docs", target: "/o/r/-/blob/feature/x/docs/guide.md#top", ok: true},
		{dest: "../LICENSE", dir: "docs", target: "/o/r/-/blob/feature/x/LICENSE", ok: true},
		{dest: "/abs/path.txt", dir: "docs", target: "/o/r/-/blob/feature/x/abs/path.txt", ok: true},
		{dest: "./", dir: "docs", target: "/o/r/-/blob/feature/x/docs", ok: true},
		{dest: "..", dir: "docs", target: "/o/r/-/tree/feature/x", ok: true},
		{dest: "#section", target: "#section", ok: true},
		{dest: "a%20b.md", target: "/o/r/-/blob/feature/x/a%20b.md", ok: true},
		{dest: "/../x", dir: "docs", target: "/o/r/-/blob/feature/x/x", ok: true}, // cannot climb above the root
		{dest: "img/logo.png", image: true, target: "/o/r/-/raw/feature/x/img/logo.png", ok: true},
		{dest: "logo.png?raw=true#frag", image: true, target: "/o/r/-/raw/feature/x/logo.png", ok: true},
		// Refused outright.
		{dest: "javascript:alert(1)"}, {dest: "JaVaScRiPt:alert(1)"}, {dest: " javascript:alert(1)"},
		{dest: "java\tscript:alert(1)"}, {dest: "vbscript:x"}, {dest: "data:text/html,<script>"},
		{dest: "data:image/png;base64,AAAA", image: true}, {dest: "file:///etc/passwd"}, {dest: "ftp://example.com/x"},
		{dest: "../../etc/passwd"}, {dest: "../x", dir: ""}, {dest: `\\evil.example\x`},
		{dest: `/\evil.example`}, {dest: "%zz"}, {dest: "#frag", image: true}, {dest: "", image: true}, {dest: ""},
		{dest: "..", image: true, dir: "docs"}, {dest: "a\x00b"}, {dest: "http://[::1"},
	} {
		target, remote, ok := testLinks(tc.dir).resolve(tc.dest, tc.image)
		if target != tc.target || remote != tc.remote || ok != tc.ok {
			t.Errorf("resolve(%q, image=%v, dir=%q) = %q, %v, %v; want %q, %v, %v",
				tc.dest, tc.image, tc.dir, target, remote, ok, tc.target, tc.remote, tc.ok)
		}
	}
}

func TestRenderMarkdown(t *testing.T) {
	for name, tc := range map[string]struct {
		src      string
		want     []string
		wantNone []string
	}{
		"raw html is dropped": {
			src:      "a <script>alert(1)</script> b\n\n<iframe src=x></iframe>\n\n<img src=x onerror=alert(1)>\n",
			want:     []string{"<!-- raw HTML omitted -->"},
			wantNone: []string{"<script", "<iframe", "<img", "onerror"},
		},
		"script links lose the link": {
			src:      "[one](javascript:alert(1)) [two](JAVASCRIPT:alert(1)) [three](data:text/html,x) [four](vbscript:x)",
			want:     []string{"one two three four"},
			wantNone: []string{"<a", "javascript", "data:"},
		},
		"reference links are checked too": {
			src:      "[ref][1]\n\n[1]: javascript:alert(1)\n",
			want:     []string{"<p>ref</p>"},
			wantNone: []string{"<a", "javascript"},
		},
		"attributes cannot be injected": {
			src:      `[x](https://example.com/"onmouseover="alert(1)) [y](<https://example.com/a b> "ti\"tle")`,
			wantNone: []string{`"onmouseover="`, `"tle"`},
			want:     []string{`href="https://example.com/%22onmouseover=%22alert(1)"`, `title="ti&quot;tle"`},
		},
		"relative links stay in the repository": {
			src:  "[doc](docs/a.md) ![pic](docs/p.png) [up](../../x)",
			want: []string{`<a href="/o/r/-/blob/feature/x/docs/a.md">doc</a>`, `<img src="/o/r/-/raw/feature/x/docs/p.png" alt="pic">`, " up"},
		},
		"remote images become links": {
			src:      "![alt *text*](https://tracker.example/p.gif) ![](http://x.example/y.png) ![z](javascript:alert(1))",
			want:     []string{`<a href="https://tracker.example/p.gif">alt text</a>`, `<a href="http://x.example/y.png">image</a>`, " z"},
			wantNone: []string{"<img", "javascript"},
		},
		"an image inside a link": {
			src:  "[![badge](https://ci.example/b.svg)](https://ci.example/run)",
			want: []string{`<a href="https://ci.example/run"><a href="https://ci.example/b.svg">badge</a></a>`},
		},
		"autolinks": {
			src:      "<https://example.com/x> <ftp://example.com/y> www.example.org <me@example.com>",
			want:     []string{`<a href="https://example.com/x">`, `<a href="http://www.example.org">`, `<a href="mailto:me@example.com">`, "ftp://example.com/y"},
			wantNone: []string{`href="ftp:`},
		},
		"alt text keeps code and line breaks": {
			src:  "![the `--flag`\n*option* <https://e.example>](a.png) ![x `y`\nz](https://e.example/i.png)",
			want: []string{"alt=\"the --flag\noption https://e.example\"", "<a href=\"https://e.example/i.png\">x y\nz</a>"},
		},
		"character references cannot hide a scheme": {
			src:      "[a](javascript&#58;alert(1)) [b](javascrip&#116;:alert(1)) [c](javascript&colon;alert(1)) ![d](data&#x3a;x)\n\n[e]\n\n[e]: vbscript&#58;x\n",
			want:     []string{"<p>a b c d</p>", "<p>e</p>"},
			wantNone: []string{"<a", "<img"},
		},
		"references are decoded once": {
			src:  "[a](x&amp;y.md) [q](https://e.example/?a=1&amp;b=2) [&amp;lt;b&gt;](javascript:x) ![&amp;lt;](p.png)",
			want: []string{`href="/o/r/-/blob/feature/x/x&amp;y.md"`, `href="https://e.example/?a=1&amp;b=2"`, " &amp;lt;b&gt; ", `alt="&amp;lt;"`},
		},
		"tables align without styles": {
			src:      "| a | b |\n|:-:|--:|\n| 1 | 2 |\n\n~~gone~~\n\n- [x] done\n",
			want:     []string{`<th align="center">a</th>`, `<td align="right">2</td>`, "<del>gone</del>", `type="checkbox"`},
			wantNone: []string{"style="},
		},
		"code is escaped": {
			src:  "```html\n<script>alert(1)</script>\n```\n\n`<b>`\n",
			want: []string{"&lt;script&gt;alert(1)&lt;/script&gt;", "<code>&lt;b&gt;</code>", `class="language-html"`},
		},
		"text is escaped": {
			src:  "1 < 2 & \"quotes\" &lt;b&gt; \\<i>\n",
			want: []string{"1 &lt; 2 &amp; &quot;quotes&quot; &lt;b&gt; &lt;i&gt;"},
		},
	} {
		html, ok := renderMarkdown([]byte(tc.src), testLinks(""))
		if !ok {
			t.Errorf("%s: refused", name)
		}
		out := string(html)
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: output lacks %q:\n%s", name, want, out)
			}
		}
		for _, bad := range tc.wantNone {
			if strings.Contains(out, bad) {
				t.Errorf("%s: output contains %q:\n%s", name, bad, out)
			}
		}
	}
}

// paddedTable is a table of the given width whose rows have one cell each.
func paddedTable(prefix string, columns, rows int) string {
	return prefix + strings.Repeat("|a", columns) + "|\n" + prefix + strings.Repeat("|-", columns) + "|\n" +
		strings.Repeat(prefix+"b\n", rows)
}

func TestMarkdownHostile(t *testing.T) {
	for name, src := range map[string]string{
		"the test readme":  readme,
		"thematic breaks":  "a\n\n" + strings.Repeat("-", 80) + "\n\n" + strings.Repeat("* ", 40) + "\n\n" + strings.Repeat("=", 80) + "\n",
		"nested lists":     "- a\n  - b\n    - c\n      - d\n        - e\n",
		"quoted reply":     "> > > three deep\n",
		"many links":       strings.Repeat("[a](b) (c) [d]\n", 2000),
		"lisp in a fence":  "```\n" + strings.Repeat("(defun f (x)\n", 20) + "```\n",
		"parens reset":     strings.Repeat("an aside (never closed\n\n", 200),
		"table":            "| a | b |\n|---|---|\n| 1 | 2 |\n",
		"large full table": strings.Repeat("|a", 100) + "|\n" + strings.Repeat("|-", 100) + "|\n" + strings.Repeat(strings.Repeat("|b", 100)+"|\n", 300),
		"sparse table":     paddedTable("", 20, 500),
		"empty":            "",
		"deep but allowed": strings.Repeat(">", maxMarkdownNesting) + " x",
	} {
		if markdownHostile([]byte(src)) {
			t.Errorf("%s: ordinary markdown was refused", name)
		}
	}
	for name, src := range hostileReadmes {
		if name == "over the cap" || markdownHostile([]byte(src)) {
			continue
		}
		if _, ok := renderMarkdown([]byte(src), testLinks("")); ok {
			t.Errorf("%s: not recognised", name)
		}
	}
}

// The limit is on what links expand to, page path included, not on how many
// there are or how often a reference is used.
func TestMarkdownLinkBytes(t *testing.T) {
	badge := "[a]: https://e.example/" + strings.Repeat("x", 100) + " \"title\"\n\n" + strings.Repeat("[a] ", 5000)
	if _, ok := renderMarkdown([]byte(badge), testLinks("")); !ok {
		t.Error("a short reference used often was refused")
	}
	relative := []byte(strings.Repeat("[a](b) ", 5000))
	if _, ok := renderMarkdown(relative, testLinks("docs")); !ok {
		t.Error("many relative links were refused")
	}
	if _, ok := renderMarkdown(relative, testLinks(strings.Repeat("deep/", 200))); ok {
		t.Error("relative links under a long path were not refused")
	}
}

// Whatever the markdown, the output has no element that runs or loads
// anything, and no attribute but the few the renderer writes itself.
func FuzzRenderMarkdown(f *testing.F) {
	for _, s := range []string{
		readme, "[a](javascript:x)", "![a](//x/y)", "<script>", "[a]: data:x\n[a]", "<a href=\"x\" onclick=y>", "```\n<x>\n```",
		"[x](<java\nscript:alert(1)>)", "![a](x \"t\")", "<javascript:alert(1)>", "| a |\n|:-|\n| <b> |",
		"[a](javascript&#58;x)", "![a `<b>`](x.png)", "<a@b.example>", "- [x] [a](data&colon;x)", "[a](x&quot;onclick=y)",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		html, _ := renderMarkdown([]byte(src), testLinks("d"))
		out := strings.ToLower(string(html))
		for _, bad := range []string{"<script", "<iframe", "<object", "<embed", "<style", "<form", "<svg", "<base", "<meta", "<link"} {
			if strings.Contains(out, bad) {
				t.Fatalf("output has %q:\n%s", bad, out)
			}
		}
		for _, part := range strings.Split(out, "<")[1:] {
			tag, _, _ := strings.Cut(part, ">")
			for _, attr := range []string{" on", " style=", " srcset=", " formaction="} {
				if strings.Contains(tag, attr) && strings.Contains(tag, "=") && !strings.HasPrefix(tag, "!--") {
					if attr != " on" || hasEventAttr(tag) {
						t.Fatalf("tag <%s> has attribute %q", tag, attr)
					}
				}
			}
			for _, attr := range []string{`href="`, `src="`} {
				_, value, ok := strings.Cut(tag, attr)
				if !ok {
					continue
				}
				value, _, _ = strings.Cut(value, `"`)
				if !safeURL(value, attr == `src="`) {
					t.Fatalf("tag <%s> has URL %q", tag, value)
				}
			}
		}
	})
}

// hasEventAttr reports whether a tag has an attribute named on*, outside
// quoted values.
func hasEventAttr(tag string) bool {
	inQuote := false
	for i := 0; i < len(tag); i++ {
		switch {
		case tag[i] == '"':
			inQuote = !inQuote
		case !inQuote && strings.HasPrefix(tag[i:], " on"):
			rest := tag[i+3:]
			if j := strings.IndexAny(rest, "= "); j > 0 && rest[j] == '=' {
				return true
			}
		}
	}
	return false
}

func safeURL(u string, image bool) bool {
	if strings.HasPrefix(u, "/o/r/-/raw/") {
		return true
	}
	if image {
		return false
	}
	for _, prefix := range []string{"/o/r/-/", "#", "http://", "https://", "mailto:"} {
		if strings.HasPrefix(u, prefix) {
			return true
		}
	}
	return u == ""
}
