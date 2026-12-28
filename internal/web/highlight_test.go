package web

import (
	"context"
	"html/template"
	"iter"
	"strings"
	"testing"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/lexers"
)

// libraryHTTP is the HTTP lexer messageLexer replaces: a package variable is
// set before init registers the replacement.
var libraryHTTP = lexers.Get("http")

// quotedIn holds a file name and the code block around an HTTP message for
// each format whose blocks can hold one.
var quotedIn = map[string][2]string{
	"a.md":     {"```http\n", "```\n"},
	"a.mdx":    {"```http\n", "```\n"},
	"a.org":    {"#+begin_src http\n", "#+end_src\n"},
	"a.gmi":    {"```http\n", "```\n"},
	"a.mess":   {":: http\n", "::\n"},
	"a.raku":   {"=begin code :lang<http>\n", "=end code\n"},
	"a.art":    {"{!http\n", "}\n"},
	"a.svelte": {"<style lang=\"http\">", "</style>\n"},
}

// A template that is the body of a quoted HTTP message is stopped at the
// match during which its page gave up, although its lexer reads all of it
// before its first token.
func TestFormatStopsInsideMessageBody(t *testing.T) {
	var stop chan struct{}
	matched := 0
	count := chroma.EmitterFunc(func(groups []string, _ *chroma.LexerState) iter.Seq[chroma.Token] {
		if matched++; matched == 3 {
			close(stop)
		}
		return chroma.Literator(chroma.Token{Type: chroma.Text, Value: groups[0]})
	})
	config := &chroma.Config{Name: "test template", MimeTypes: []string{"application/x-test-template"}}
	lexers.Register(chroma.DelegatingLexer(lexers.Fallback, chroma.MustNewLexer(config, func() chroma.Rules {
		return chroma.Rules{"root": {{Pattern: `x`, Type: count}, {Pattern: `\n`, Type: chroma.Text}}}
	})))
	message := "POST / HTTP/1.1\nContent-Type: application/x-test-template\n\n" + strings.Repeat("x", 100) + "\n"
	for name, block := range quotedIn {
		stop, matched = make(chan struct{}), 0
		if out, ok := format(lexers.Match(name), block[0]+message+block[1], stop); ok || out != "" || matched != 3 {
			t.Errorf("%s stopped at match 3 of the body: %v, %d bytes after %d matches", name, ok, len(out), matched)
		}
	}
}

// Quoted messages look as they do with the library's own lexer.
func TestMessageLexerMatchesLibrary(t *testing.T) {
	if lexers.Get("http") == libraryHTTP {
		t.Fatal("the library's HTTP lexer is still registered")
	}
	const php = "<p><?php echo 1; ?></p>\n"
	for name, message := range map[string]string{
		"request":           "GET /a?b=c HTTP/1.1\nHost: example.com\nAccept: a,\n  b\n\n",
		"no content type":   "POST / HTTP/2\nHost: e\n\nplain body\n",
		"json":              "HTTP/1.1 200 OK\ncontent-type: application/json; charset=utf-8\n\n{\"a\": [1, true]}\n",
		"json suffix":       "HTTP/1.1 400 Bad Request\nContent-Type: application/problem+json\n\n{\"a\": 1}\n",
		"unknown type":      "HTTP/1.1 200\nContent-Type: application/x-unknown\n\nbody\n",
		"unknown suffix":    "HTTP/1.1 200\nContent-Type: a/b+unknown\n\nbody\n",
		"malformed type":    "HTTP/1.1 200\nContent-Type: +\n\nbody\n",
		"last type counts":  "HTTP/1.1 200\nContent-Type: text/html\nContent-Type: application/json\n\n{\"a\": 1}\n",
		"template":          "POST / HTTP/1.1\nContent-Type: application/x-php\n\n" + php,
		"not a message":     "hello\n",
		"carriage returns":  "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"a\": 1}\r\n",
		"no final newline":  "HTTP/1.1 200 OK\nContent-Type: application/json\n\n{\"a\": 1}",
		"comment at end":    "POST / HTTP/1.1\nContent-Type: text/x-csrc\n\nint a; // c",
		"headers, no break": "HTTP/1.1 200 OK\nContent-Type: application/json",
	} {
		want, wantOK := format(libraryHTTP, message, nil)
		got, ok := format(lexers.Get("http"), message, nil)
		if !wantOK || !ok || got != want {
			t.Errorf("%s: %v\n%s\nthe library's (%v):\n%s", name, ok, got, wantOK, want)
		}
	}
	// In every format the body reaches its own lexer: only that one knows
	// "<?php" as a preprocessor comment.
	for name, block := range quotedIn {
		message := "POST / HTTP/1.1\nContent-Type: application/x-php\n\n" + php
		out, ok := format(lexers.Match(name), block[0]+message+block[1], make(chan struct{}))
		if !ok || !strings.Contains(string(out), `<span class="cp">&lt;?php</span>`) {
			t.Errorf("%s: the body was not highlighted: %v %s", name, ok, out)
		}
	}
}

// Line numbers do not depend on any lexer: a stalled process can put every
// expression past maxMatch, the library's fallback lexer's included. Not
// parallel, as it replaces that lexer for the whole package.
func TestPlainFallbackNeedsNoLexer(t *testing.T) {
	fallback := lexers.Fallback
	defer func() { lexers.Fallback = fallback }()
	lexers.Fallback = chroma.MustNewLexer(&chroma.Config{Name: "stalled"}, func() chroma.Rules {
		return chroma.Rules{"root": {{Pattern: `.`, Type: chroma.EmitterFunc(
			func([]string, *chroma.LexerState) iter.Seq[chroma.Token] { panic("match timeout") })}}}
	})
	h := &Handler{
		renders:   newRenderPool(-1, func(kind string) { t.Errorf("fallback of %s", kind) }),
		highlight: func(chroma.Lexer, string, <-chan struct{}) (template.HTML, bool) { return "", false },
	}
	const line = `<span class="line"><span class="cl">`
	for name, c := range map[string]struct {
		source, code string
		lines        int
	}{
		"empty":            {"", "", 0},
		"markup":           {"<b>&\n", line + "&lt;b&gt;&amp;\n</span></span>", 1},
		"no final newline": {"a\n\nb", line + "a\n</span></span>" + line + "\n</span></span>" + line + "b</span></span>", 3},
		"carriage returns": {"a\r\nb\rc", line + "a\n</span></span>" + line + "b\n</span></span>" + line + "c</span></span>", 3},
		"invalid UTF-8":    {"\xe9\xe9", line + "\ufffd\ufffd</span></span>", 1},
	} {
		// a.go has a lexer, which fails; a.unknown has none.
		for _, file := range []string{"a.go", "a.unknown"} {
			out := string(h.code(context.Background(), file, []byte(c.source)))
			if !strings.Contains(out, "<code>"+c.code+"</code>") || strings.Count(out, ` id="L`) != c.lines {
				t.Errorf("%s in %s: want %d numbered lines of %q, got:\n%s", name, file, c.lines, c.code, out)
			}
		}
	}
}
