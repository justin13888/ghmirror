package web

import (
	"bytes"
	"context"
	"html/template"
	"net/url"
	"path"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/renderer/html"
	"github.com/yuin/goldmark/v2/text"

	"github.com/justin13888/ghmirror/internal/mirror"
)

// markdownParser and markdownRenderer render READMEs. Raw HTML is not
// enabled (goldmark drops it unless asked otherwise), and table alignment
// uses the align attribute because the content security policy forbids
// inline styles. Both are safe for concurrent use.
var (
	markdownParser = parser.New(parser.WithExtensions(
		extension.NewTableParser(),
		extension.NewStrikethroughParser(),
		extension.NewLinkifyParser(),
		extension.NewTaskListItemParser(),
	))
	markdownRenderer = html.New(html.WithExtensions(
		extension.NewTableHTMLRenderer(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)),
		extension.NewStrikethroughHTMLRenderer(),
		extension.NewTaskListItemHTMLRenderer(),
	))
)

const (
	// maxMarkdown is the largest README rendered as markdown; a larger one
	// is shown as text. Output can still grow with the square of that,
	// from padded tables and reused link references; the limits below
	// bound both.
	maxMarkdown = 64 << 10
	// maxMarkdownNesting is how deep block quotes and list items, or open
	// brackets and parentheses within one paragraph, may go before a
	// document is taken for an attack on the parser rather than prose.
	maxMarkdownNesting = 32
	// maxMarkdownCells is how many table cells a document may render to.
	// Every row is padded to the width of its table, so a wide table with
	// short rows renders to gigabytes. A table whose rows are written out
	// takes at least a byte per cell and never gets here.
	maxMarkdownCells = maxMarkdown
	// maxMarkdownLinkBytes is how many bytes of destinations and titles
	// the links and images of a document may come to. Every use of a
	// reference repeats the whole of its definition, and every relative
	// link gains the path of its page, so a small document can ask for
	// hundreds of megabytes.
	maxMarkdownLinkBytes = 1 << 20
)

// markdownHostile reports input shaped to make the parser slow or its
// output huge: container markers or unclosed link syntax nested far beyond
// what writing produces, or tables of mostly missing cells. It errs on the
// side of refusing; the cost of a refusal is a README shown as text. What
// links expand to is only known once parsed: renderMarkdown bounds that.
func markdownHostile(src []byte) bool {
	brackets, parens, columns, cells := 0, 0, 0, 0
	for line := range bytes.SplitSeq(src, []byte{'\n'}) {
		// Only what the parser takes for a blank line: Unicode spaces are text.
		if len(bytes.Trim(line, " \t\r")) == 0 {
			brackets, parens, columns = 0, 0, 0 // inline syntax and tables end with the paragraph
			continue
		}
		columns = max(columns, tableColumns(line))
		if cells += columns; cells > maxMarkdownCells {
			return true
		}
		if containerDepth(line) > maxMarkdownNesting {
			return true
		}
		for _, c := range line {
			switch c {
			case '[':
				brackets++
			case ']':
				brackets = max(brackets-1, 0)
			case '(':
				parens++
			case ')':
				parens = max(parens-1, 0)
			}
		}
		if brackets > maxMarkdownNesting || parens > maxMarkdownNesting {
			return true
		}
	}
	return false
}

// tableColumns returns the number of columns a table delimiter row sets,
// zero for any other line.
func tableColumns(line []byte) int {
	line = bytes.TrimLeft(line, "> \t")
	if bytes.IndexByte(line, '|') < 0 || len(bytes.Trim(line, "|-: \t\r")) != 0 {
		return 0
	}
	columns := 0
	for i, c := range line {
		if c == '-' && (i == 0 || line[i-1] != '-') {
			columns++
		}
	}
	return columns
}

// containerDepth counts the block quote and list markers a line opens
// with. A line of nothing but markers is a thematic break, not nesting.
func containerDepth(line []byte) int {
	depth, i := 0, 0
	for ; i < len(line); i++ {
		switch c := line[i]; {
		case c == ' ' || c == '\t':
		case c == '>':
			depth++
		case (c == '-' || c == '*' || c == '+') && i+1 < len(line) && (line[i+1] == ' ' || line[i+1] == '\t'):
			depth++
		default:
			return depth
		}
	}
	if bytes.IndexByte(line, '>') < 0 {
		return 0
	}
	return depth
}

// markdown renders a README through the render pool and its cache. It
// reports false when the document is refused, no slot is free or the
// render overruns its budget; the caller then shows the text as written.
func (h *Handler) markdown(ctx context.Context, key string, src []byte, links mdLinks) (template.HTML, bool) {
	if len(src) > maxMarkdown || markdownHostile(src) {
		h.renders.fallback(renderMarkdownKind)
		return "", false
	}
	if out, ok := h.renders.cached(key); ok {
		return out, true
	}
	accepted := false // written by the job, read only once it has ended
	out, ok := h.renders.run(ctx, renderMarkdownKind, func(<-chan struct{}) template.HTML {
		var html template.HTML
		html, accepted = renderMarkdown(src, links) // goldmark cannot be stopped part-way
		return html
	})
	if !ok {
		return "", false
	}
	if !accepted {
		h.renders.fallback(renderMarkdownKind)
		return "", false
	}
	h.renders.store(key, out)
	return out, true
}

// mdLinks resolves the links of a markdown file at dir in rev.
type mdLinks struct {
	links links
	rev   string
	dir   string
	// foreign: the text is not a file of the repository, so it has no
	// relative links.
	foreign bool
}

// resolve maps a link destination to where it may lead.
//
//   - http, https and mailto URLs are kept (remote is true);
//   - a relative path becomes the blob page of that file in the same
//     revision, or its raw bytes when it is an image's source;
//   - anything else (javascript:, data:, file:, a path that leaves the
//     repository) is refused.
func (m mdLinks) resolve(dest string, image bool) (target string, remote, ok bool) {
	if strings.ContainsAny(dest, "\\\x00\r\n\t") {
		return "", false, false
	}
	u, err := url.Parse(dest)
	if err != nil {
		return "", false, false
	}
	switch strings.ToLower(u.Scheme) {
	case "":
	case "http", "https":
		// With a host: "https:x" would be a relative reference in disguise.
		return dest, true, u.Host != ""
	case "mailto":
		return dest, true, true
	default:
		return "", false, false
	}
	if u.Host != "" {
		return "https:" + dest, true, true // scheme-relative
	}
	if m.foreign {
		return "", false, false
	}
	fragment := ""
	if u.Fragment != "" && !image {
		fragment = "#" + u.EscapedFragment()
	}
	if u.Path == "" {
		return fragment, false, fragment != ""
	}
	p := path.Join(m.dir, u.Path)
	if strings.HasPrefix(u.Path, "/") {
		p = path.Clean(u.Path)[1:] // from the repository root, as forges read it
	}
	if p == "." {
		p = ""
	}
	if p == ".." || strings.HasPrefix(p, "../") || !mirror.ValidPath(p) {
		return "", false, false
	}
	switch {
	case image && p == "":
		return "", false, false
	case image:
		return m.links.Raw(m.rev, p), false, true
	case p == "":
		return m.links.Tree(m.rev, "") + fragment, false, true
	}
	// The blob page sends directories on to the tree page.
	return m.links.Blob(m.rev, p) + fragment, false, true
}

// renderMarkdown turns untrusted markdown into HTML that is safe to embed:
// no raw HTML, links only to safe schemes or into the repository, and no
// image fetched from anywhere but this server. It reports false, before
// rendering, when links and images exceed maxMarkdownLinkBytes.
func renderMarkdown(src []byte, links mdLinks) (template.HTML, bool) {
	doc := markdownParser.Parse(src)
	var replace []ast.Node
	linkBytes := 0
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Link:
			dest := node.Destination.Value(src)
			target, _, ok := links.resolve(dest, false)
			linkBytes += max(len(dest), len(target)) + len(node.Title.Value(src))
			if ok {
				node.Destination = literal(target)
			} else {
				replace = append(replace, n)
			}
		case *ast.Image:
			dest := node.Destination.Value(src)
			target, remote, ok := links.resolve(dest, true)
			linkBytes += max(len(dest), len(target)) + len(node.Title.Value(src))
			if ok && !remote {
				node.Destination = literal(target)
				// The renderer leaves code spans and autolinks out of the alt text.
				label := plainText(node, src)
				node.RemoveChildren()
				node.AppendChild(ast.NewText(literal(label)))
			} else {
				replace = append(replace, n)
			}
		case *ast.AutoLink:
			if _, remote, ok := links.resolve(node.Destination.Value(src), false); !ok || !remote {
				replace = append(replace, n)
			}
		}
		if linkBytes > maxMarkdownLinkBytes {
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	if linkBytes > maxMarkdownLinkBytes {
		return "", false
	}
	for _, n := range replace {
		demote(n, src, links)
	}
	var buf bytes.Buffer
	if err := markdownRenderer.Render(&buf, src, doc); err != nil {
		return template.HTML(template.HTMLEscapeString(string(src))), true //nolint:gosec // G203: escaped just here
	}
	// Safe to mark as HTML: goldmark escapes all text and attribute values
	// and was not given WithUnsafe, and every URL was vetted above.
	return template.HTML(buf.String()), true //nolint:gosec // G203: see above
}

// literal is a node value taken as it is: already decoded, so that nothing
// in it is read as an escape or a character reference again.
func literal(s string) text.SingleLineValue {
	return text.NewSingleLineValueFromString(s, text.IdentityDecoder)
}

// demote replaces a link or image that may not be rendered as such. A
// remote image becomes a plain link to it (the browser must not load it);
// everything else becomes its text.
func demote(n ast.Node, src []byte, links mdLinks) {
	parent := n.Parent()
	if parent == nil {
		return
	}
	label := plainText(n, src)
	if img, ok := n.(*ast.Image); ok {
		if target, remote, ok := links.resolve(img.Destination.Value(src), true); ok && remote {
			if label == "" {
				label = "image"
			}
			link := ast.NewLink(literal(target))
			link.AppendChild(ast.NewText(literal(label)))
			parent.ReplaceChild(n, link)
			return
		}
	}
	parent.ReplaceChild(n, ast.NewText(literal(label)))
}

// plainText collects the text under a node, decoded.
func plainText(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch t := c.(type) {
		case *ast.Text:
			b.WriteString(t.Value.Value(src))
			if t.SoftLineBreak() || t.HardLineBreak() {
				b.WriteByte('\n')
			}
		case *ast.CodeSpan:
			b.WriteString(t.Value.Value(src))
		case *ast.AutoLink:
			b.WriteString(t.Label.Value(src))
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}
