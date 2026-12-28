package web

import (
	"bytes"
	"context"
	"html/template"
	"iter"
	"runtime"
	"strings"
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

func init() {
	// The library reads its limit when a lexer is first used.
	chroma.MatchTimeout = maxMatch
	// Takes the place of the library's HTTP lexer wherever a code block
	// names it.
	lexers.Register(messageLexer())
}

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
	if out, ok := printTokens(plainTokens(source)); ok {
		return out
	}
	return plainPre(data)
}

// lineBreaks makes every line break one newline, as lexers do.
var lineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// plainTokens is source as one token of plain text, which prints as the
// library's fallback lexer would print it. That lexer matches expressions, so
// maxMatch bounds it too, and maxMatch is real time: a process stalled that
// long would lose its line numbers together with its highlighting.
func plainTokens(source string) iter.Seq[chroma.Token] {
	return func(yield func(chroma.Token) bool) {
		// Through runes, as lexers read: each invalid byte becomes U+FFFD.
		yield(chroma.Token{Type: chroma.Text, Value: string([]rune(lineBreaks.Replace(source)))})
	}
}

// messageLexer is the library's HTTP lexer, except that it can be stopped
// inside a message's body. The library gives the body to the lexer of its
// content type without the trace hook stoppable relies on, and a template
// lexer can then spend minutes before its first token; an emitter passes the
// hook on.
func messageLexer() chroma.Lexer {
	config := &chroma.Config{Name: "HTTP", Aliases: []string{"http"}, NotMultiline: true, DotAll: true}
	return chroma.MustNewLexer(config, func() chroma.Rules {
		return chroma.Rules{
			"root": {
				{
					Pattern: `(GET|POST|PUT|DELETE|HEAD|OPTIONS|TRACE|PATCH|CONNECT)( +)([^ ]+)( +)(HTTP)(/)([123](?:\.[01])?)(\r?\n|\Z)`,
					Type: chroma.ByGroups(chroma.NameFunction, chroma.Text, chroma.NameNamespace, chroma.Text,
						chroma.KeywordReserved, chroma.Operator, chroma.LiteralNumber, chroma.Text),
					Mutator: chroma.Push("headers"),
				},
				{
					Pattern: `(HTTP)(/)([123](?:\.[01])?)( +)(\d{3})( *)([^\r\n]*)(\r?\n|\Z)`,
					Type: chroma.ByGroups(chroma.KeywordReserved, chroma.Operator, chroma.LiteralNumber, chroma.Text,
						chroma.LiteralNumber, chroma.Text, chroma.NameException, chroma.Text),
					Mutator: chroma.Push("headers"),
				},
			},
			"headers": {
				{Pattern: `([^\s:]+)( *)(:)( *)([^\r\n]+)(\r?\n|\Z)`, Type: chroma.EmitterFunc(messageHeader)},
				{Pattern: `([\t ]+)([^\r\n]+)(\r?\n|\Z)`, Type: chroma.ByGroups(chroma.Text, chroma.Literal, chroma.Text)},
				{Pattern: `\r?\n`, Type: chroma.Text, Mutator: chroma.Push("content")},
			},
			"content": {{Pattern: `.+`, Type: chroma.EmitterFunc(messageBody)}},
		}
	})
}

// contentTypeKey is where messageHeader leaves the content type for
// messageBody.
type contentTypeKey struct{}

func messageHeader(groups []string, state *chroma.LexerState) iter.Seq[chroma.Token] {
	if strings.EqualFold(groups[1], "content-type") {
		contentType, _, _ := strings.Cut(groups[5], ";")
		state.Set(contentTypeKey{}, strings.TrimSpace(contentType))
	}
	return chroma.ByGroups(chroma.Name, chroma.Text, chroma.Operator, chroma.Text, chroma.Literal, chroma.Text).Emit(groups, state)
}

func messageBody(groups []string, state *chroma.LexerState) iter.Seq[chroma.Token] {
	contentType, _ := state.Get(contentTypeKey{}).(string)
	if contentType == "" {
		return chroma.Generic.Emit(groups, state)
	}
	lexer := lexers.MatchMimeType(contentType)
	if lexer == nil {
		// application/problem+json is lexed as application/json.
		kind, subtype, _ := strings.Cut(contentType, "/")
		if plus := strings.LastIndex(subtype, "+"); plus >= 0 {
			lexer = lexers.MatchMimeType(kind + "/" + subtype[plus+1:])
		}
	}
	if lexer == nil {
		return chroma.Text.Emit(groups, state)
	}
	// Only the trace hook is passed on. chroma.UsingLexer would also mark the
	// body as a fragment, and a fragment without a final newline is not given
	// the one that many lexers need to recognise its last line.
	trace := chroma.NewTokeniseOptions(state.Nested("root")).Trace
	tokens, err := lexer.Tokenise(groups[0], chroma.WithTrace(trace))
	if err != nil {
		return chroma.Text.Emit(groups, state)
	}
	return tokens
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
		return lexAndPrint(lexer, source)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		out, ok = lexAndPrint(&stoppable{Lexer: lexer, stop: stop}, source)
	}()
	<-ended
	return out, ok
}

// lexAndPrint is format without the stop. Runs of one token type are merged
// above the lexer it is given: a merged token can take thousands of matches,
// all of them made before anything above it runs.
func lexAndPrint(lexer chroma.Lexer, source string) (template.HTML, bool) {
	tokens, err := chroma.Coalesce(lexer).Tokenise(source)
	if err != nil {
		return "", false
	}
	return printTokens(tokens)
}

// printTokens renders tokens with line numbers. A lexer that fails part-way
// panics; the formatter turns that into its error.
func printTokens(tokens iter.Seq[chroma.Token]) (template.HTML, bool) {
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
