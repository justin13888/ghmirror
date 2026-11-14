package web

import (
	"bytes"
	"html/template"
	"time"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
)

// maxHighlight is the largest file that is tokenised; larger ones are
// printed plain. Lexers are regular expressions run over untrusted text.
const maxHighlight = 256 << 10

// highlightBudget is how long tokenising one file may take before the page
// falls back to plain text. A variable so a test can exhaust it.
var highlightBudget = 2 * time.Second

// codeFormatter emits CSS classes only: the content security policy
// forbids inline styles. Lines are numbered and linkable as #L<n>.
var codeFormatter = chromahtml.New(
	chromahtml.WithClasses(true),
	chromahtml.WithLineNumbers(true),
	chromahtml.LineNumbersInTable(true),
	chromahtml.WithLinkableLineNumbers(true, "L"),
)

// highlight renders source with line numbers, coloured by the lexer the
// file name selects when the file is small enough and the lexer finishes
// in time, plain otherwise.
func highlight(name string, data []byte) template.HTML {
	source := string(data)
	if len(data) <= maxHighlight {
		if lexer := lexers.Match(name); lexer != nil {
			if out, ok := format(chroma.Coalesce(lexer), source, time.Now().Add(highlightBudget)); ok {
				return out
			}
		}
	}
	if out, ok := format(lexers.Fallback, source, time.Time{}); ok {
		return out
	}
	// Not reachable with the plain lexer; still never lose the content.
	return template.HTML("<pre>" + template.HTMLEscapeString(source) + "</pre>") //nolint:gosec // G203: escaped just here
}

// format tokenises and renders; ok is false when the lexer failed or ran
// past the deadline (zero: none).
func format(lexer chroma.Lexer, source string, deadline time.Time) (template.HTML, bool) {
	tokens, err := lexer.Tokenise(nil, source)
	if err != nil {
		return "", false
	}
	late := false
	bounded := chroma.Iterator(func() chroma.Token {
		if !deadline.IsZero() && time.Now().After(deadline) {
			late = true
			return chroma.EOF
		}
		return tokens()
	})
	var buf bytes.Buffer
	if err := codeFormatter.Format(&buf, styles.Fallback, bounded); err != nil || late {
		return "", false
	}
	// Safe to mark as HTML: the formatter escapes every token and, with
	// classes on, writes no attribute taken from the source.
	return template.HTML(buf.String()), true //nolint:gosec // G203: see above
}

// highlightCSS is the stylesheet for the classes codeFormatter writes, in
// a light and a dark variant.
func highlightCSS() ([]byte, error) {
	var buf bytes.Buffer
	if err := codeFormatter.WriteCSS(&buf, styles.Get("github")); err != nil {
		return nil, err
	}
	buf.WriteString("@media (prefers-color-scheme: dark) {\n")
	if err := codeFormatter.WriteCSS(&buf, styles.Get("github-dark")); err != nil {
		return nil, err
	}
	buf.WriteString("}\n")
	return buf.Bytes(), nil
}
