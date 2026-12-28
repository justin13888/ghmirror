package web

import (
	"bytes"
	"context"
	"html/template"
	"iter"
	"runtime"
	"time"

	"github.com/alecthomas/chroma/v3"
	chromahtml "github.com/alecthomas/chroma/v3/formatters/html"
	"github.com/alecthomas/chroma/v3/lexers"
	"github.com/alecthomas/chroma/v3/styles"
)

// maxHighlight is the largest file that is tokenised; larger ones are
// printed plain. Lexers are regular expressions run over untrusted text.
const maxHighlight = 256 << 10

// maxMatch bounds one attempt to match one lexer rule; past it the lexer
// fails and the file is printed plain. A lexer looks at nothing else while
// it matches, so a runaway expression holds its render slot this long at
// most, page or no page; the library's own limit is as long as the whole
// render budget.
const maxMatch = 250 * time.Millisecond

// The library reads its limit when a lexer is first used.
func init() { chroma.MatchTimeout = maxMatch }

// codeFormatter emits CSS classes only: the content security policy
// forbids inline styles. Lines are numbered and linkable as #L<n>.
var codeFormatter = chromahtml.New(
	chromahtml.WithClasses(true),
	chromahtml.WithLineNumbers(true),
	chromahtml.LineNumbersInTable(true),
	chromahtml.WithLinkableLineNumbers(true, "L"),
)

const (
	// maxNumberedLines is the most lines printed with per-line markup (a
	// number, an anchor, token spans). Each line costs over a hundred
	// bytes of HTML whatever it holds, so a file of nothing but newlines
	// would otherwise grow a hundredfold on its way to the browser.
	maxNumberedLines = 20000
	// A file with more than sparseLines lines averaging under
	// sparseLineBytes is mostly line breaks: the same amplification, below
	// the line cap.
	sparseLines     = 2000
	sparseLineBytes = 16
)

// numberable reports whether a file is printed with per-line markup.
func numberable(data []byte) bool {
	lines := bytes.Count(data, []byte{'\n'}) + 1
	return lines <= maxNumberedLines && (lines <= sparseLines || len(data)/lines >= sparseLineBytes)
}

// plainPre is the source escaped in one <pre>: output the size of its
// input.
func plainPre(data []byte) template.HTML {
	return template.HTML(`<pre class="plain">` + template.HTMLEscapeString(string(data)) + "</pre>") //nolint:gosec // G203: escaped just here
}

// code renders a file for the blob page: highlighted when it is small
// enough, a lexer exists for its name and a render slot is free and
// finishes in time; numbered plain text otherwise; and one plain block when
// numbering it would multiply its size.
func (h *Handler) code(ctx context.Context, name string, data []byte) template.HTML {
	if !numberable(data) {
		return plainPre(data)
	}
	source := string(data)
	if lexer := lexers.Match(name); lexer != nil && len(data) <= maxHighlight {
		out, ok := h.renders.run(ctx, renderHighlightKind, func(abandoned <-chan struct{}) template.HTML {
			html, _ := h.highlight(lexer, source, abandoned)
			return html
		})
		if ok && out != "" {
			return out
		}
	}
	// The plain lexer is one token per line: linear, no expressions.
	if out, ok := format(lexers.Fallback, source, nil); ok {
		return out
	}
	return plainPre(data)
}

// highlighter is the signature of format.
type highlighter func(lexer chroma.Lexer, source string, stop <-chan struct{}) (template.HTML, bool)

// stoppable is a lexer that ends the goroutine reading its tokens once stop
// is closed. It looks at stop after every match, through the library's trace
// hook, because the delegating lexers (PHTML, Svelte and other templates over
// HTML or YAML) make a whole first pass before their first token; and at
// every token, for the few lexers that do not call the hook. The hook has no
// way to report a stop, so the goroutine exits from inside it: unlike a
// panic, that needs nothing to recover it and cannot end the process.
type stoppable struct {
	chroma.Lexer
	stop <-chan struct{}
}

func (s *stoppable) exitIfStopped() {
	select {
	case <-s.stop:
		runtime.Goexit()
	default:
	}
}

func (s *stoppable) Tokenise(text string, options ...chroma.TokeniseOption) (iter.Seq[chroma.Token], error) {
	hook := chroma.WithTrace(func(chroma.Trace) { s.exitIfStopped() })
	tokens, err := s.Lexer.Tokenise(text, append(options, hook)...)
	if err != nil {
		return nil, err
	}
	return func(yield func(chroma.Token) bool) {
		for token := range tokens {
			s.exitIfStopped()
			if !yield(token) {
				return
			}
		}
	}, nil
}

// format tokenises and renders; ok is false when the lexer failed or stop
// was closed before the last token (nil: never stopped). A lexer that can be
// stopped runs on a goroutine of its own, the one stoppable ends; format
// returns when that goroutine has, so nothing is left running behind it.
func format(lexer chroma.Lexer, source string, stop <-chan struct{}) (out template.HTML, ok bool) {
	if stop == nil {
		return printTokens(lexer, source)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		out, ok = printTokens(&stoppable{Lexer: lexer, stop: stop}, source)
	}()
	<-ended
	return out, ok
}

// printTokens is format without the stop. Runs of one token type are merged
// above the lexer it is given: a merged token can take thousands of matches,
// all of them made before anything above it runs. A lexer that fails
// part-way panics; the formatter turns that into its error.
func printTokens(lexer chroma.Lexer, source string) (template.HTML, bool) {
	tokens, err := chroma.Coalesce(lexer).Tokenise(source)
	if err != nil {
		return "", false
	}
	var buf bytes.Buffer
	if err := codeFormatter.Format(&buf, styles.Fallback, tokens); err != nil {
		return "", false
	}
	// Safe to mark as HTML: the formatter escapes every token and, with
	// classes on, writes no attribute taken from the source.
	return template.HTML(buf.String()), true //nolint:gosec // G203: see above
}

// highlightCSS is the stylesheet for the classes codeFormatter writes, in
// a light and a dark variant. Neither style has a rule for every class, so
// each is confined to its own colour scheme: a class one style leaves out
// inherits the text colour around it, not the other style's rule.
func highlightCSS() ([]byte, error) {
	var buf bytes.Buffer
	for _, variant := range []struct{ scheme, style string }{
		{"light", "github"},
		{"dark", "github-dark"},
	} {
		buf.WriteString("@media (prefers-color-scheme: " + variant.scheme + ") {\n")
		if err := codeFormatter.WriteCSS(&buf, styles.Get(variant.style)); err != nil {
			return nil, err
		}
		buf.WriteString("}\n")
	}
	return buf.Bytes(), nil
}
