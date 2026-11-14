package web

import (
	"bytes"
	"context"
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
		out, ok := h.renders.run(ctx, renderHighlightKind, func() template.HTML {
			html, _ := format(chroma.Coalesce(lexer), source, time.Now().Add(highlightBudget))
			return html
		})
		if ok && out != "" {
			return out
		}
	}
	// The plain lexer is one token per line: linear, no expressions.
	if out, ok := format(lexers.Fallback, source, time.Time{}); ok {
		return out
	}
	return plainPre(data)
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
