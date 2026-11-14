package web

import (
	"bytes"
	"html/template"
	"net/url"
	"path"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"

	"github.com/justin13888/ghmirror/internal/mirror"
)

// markdown renders READMEs. Raw HTML is not enabled (goldmark drops it
// unless asked otherwise), and table alignment uses the align attribute
// because the content security policy forbids inline styles.
var markdown = goldmark.New(goldmark.WithExtensions(
	extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute)),
	extension.Strikethrough,
	extension.Linkify,
	extension.TaskList,
))

// mdLinks resolves the links of a markdown file at dir in rev.
type mdLinks struct {
	links links
	rev   string
	dir   string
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
// image fetched from anywhere but this server.
func renderMarkdown(src []byte, links mdLinks) template.HTML {
	doc := markdown.Parser().Parse(text.NewReader(src))
	var replace []ast.Node
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Link:
			if target, _, ok := links.resolve(string(node.Destination), false); ok {
				node.Destination = []byte(target)
			} else {
				replace = append(replace, n)
			}
		case *ast.Image:
			target, remote, ok := links.resolve(string(node.Destination), true)
			if ok && !remote {
				node.Destination = []byte(target)
			} else {
				replace = append(replace, n)
			}
		case *ast.AutoLink:
			if node.AutoLinkType == ast.AutoLinkEmail {
				break // rendered as mailto: by goldmark itself
			}
			if _, remote, ok := links.resolve(string(node.URL(src)), false); !ok || !remote {
				replace = append(replace, n)
			}
		}
		return ast.WalkContinue, nil
	})
	for _, n := range replace {
		demote(n, src, links)
	}
	var buf bytes.Buffer
	if err := markdown.Renderer().Render(&buf, src, doc); err != nil {
		return template.HTML(template.HTMLEscapeString(string(src))) //nolint:gosec // G203: escaped just here
	}
	// Safe to mark as HTML: goldmark escapes all text and attribute values
	// and was not given WithUnsafe, and every URL was vetted above.
	return template.HTML(buf.String()) //nolint:gosec // G203: see above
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
		if target, remote, ok := links.resolve(string(img.Destination), true); ok && remote {
			if label == "" {
				label = "image"
			}
			link := ast.NewLink()
			link.Destination = []byte(target)
			link.AppendChild(link, ast.NewString([]byte(label)))
			parent.ReplaceChild(parent, n, link)
			return
		}
	}
	parent.ReplaceChild(parent, n, ast.NewString([]byte(label)))
}

// plainText collects the text under a node.
func plainText(n ast.Node, src []byte) string {
	if auto, ok := n.(*ast.AutoLink); ok {
		return string(auto.Label(src))
	}
	var b strings.Builder
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch t := c.(type) {
		case *ast.Text:
			b.Write(t.Segment.Value(src))
		case *ast.String:
			b.Write(t.Value)
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}
