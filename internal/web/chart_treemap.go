package web

import (
	"html/template"
	"strings"
)

// treeNode is a rectangle of the treemap: an organisation with its
// repositories, or one of these.
type treeNode struct {
	Name  string
	URL   string
	Bytes int64
	// Rest marks what is not shown one by one.
	Rest     bool
	Children []treeNode
}

type box struct{ x, y, w, h float64 }

const (
	treemapHeader = 20
	charWidth     = 7.5
)

// treemap draws the nodes, the largest first, in an area of the given size.
// The width only decides the layout and which labels fit: the drawing is as
// wide as the page lets it be, and meant to be no narrower than that.
func treemap(class, label string, nodes []treeNode, width, height int) template.HTML {
	area := box{0, 0, float64(width), float64(height)}
	var w svgWriter
	// Not an image: it has links in it.
	w.add(`<svg class="chart treemap %s" role="group" aria-label="%s" width="100%%" height="%d">`, class, template.HTMLEscapeString(label), height)
	boxes := squarify(nodes, area)
	for i, n := range nodes {
		b := boxes[i]
		if len(n.Children) == 0 || b.h < 2*treemapHeader || b.w < 40 {
			// Filled like data: "org" is the look of a header.
			w.cell(n, b, area, "whole")
			continue
		}
		w.cell(n, box{b.x, b.y, b.w, treemapHeader}, area, "org")
		inner := box{b.x, b.y + treemapHeader, b.w, b.h - treemapHeader}
		for j, c := range squarify(n.Children, inner) {
			w.cell(n.Children[j], c, area, "repo")
		}
	}
	return w.done()
}

func (w *svgWriter) cell(n treeNode, b, area box, class string) {
	if n.Rest {
		class += " rest"
	}
	if n.URL != "" {
		w.add(`<a href="%s">`, template.HTMLEscapeString(n.URL))
	}
	// A nested svg cuts off what does not fit.
	w.add(`<svg x="%s" y="%.1f" width="%s" height="%.1f"><rect class="cell %s" width="100%%" height="100%%">`,
		percent(b.x, area.w), b.y, percent(b.w, area.w), b.h, class)
	w.title(n.Name + ": " + humanSize(n.Bytes))
	w.add("</rect>")
	if b.h >= 18 {
		size := humanSize(n.Bytes)
		fits := int((b.w - 10) / charWidth)
		switch {
		case b.h < 2*treemapHeader && fits > len(size)+4:
			w.text("label", "6", 14, "start", clipLabel(n.Name, fits-len(size)-3)+" · "+size)
		case fits >= 4:
			w.text("label", "6", 14, "start", clipLabel(n.Name, fits))
			if b.h >= 2*treemapHeader && fits >= len(size) {
				w.text("label size", "6", 31, "start", size)
			}
		}
	}
	w.add("</svg>")
	if n.URL != "" {
		w.add("</a>")
	}
}

func clipLabel(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimRight(string(r[:max(n-1, 1)]), "-_.") + "…"
}

// squarify lays the nodes out in the area, each as large as its bytes: rows
// along the shorter side, a row ending where its rectangles would get
// further from squares.
func squarify(nodes []treeNode, area box) []box {
	out := make([]box, 0, len(nodes))
	var total float64
	for _, n := range nodes {
		total += float64(n.Bytes)
	}
	if total <= 0 {
		return make([]box, len(nodes))
	}
	scale := area.w * area.h / total
	for start := 0; start < len(nodes); {
		side := min(area.w, area.h)
		sum, end := float64(nodes[start].Bytes)*scale, start+1
		for end < len(nodes) {
			next := sum + float64(nodes[end].Bytes)*scale
			if worst(nodes[start:end+1], scale, next, side) > worst(nodes[start:end], scale, sum, side) {
				break
			}
			sum = next
			end++
		}
		thick := 0.0
		if side > 0 {
			thick = sum / side
		}
		at := 0.0
		for _, n := range nodes[start:end] {
			long := 0.0
			if thick > 0 {
				long = float64(n.Bytes) * scale / thick
			}
			if area.w >= area.h {
				out = append(out, box{area.x, area.y + at, thick, long})
			} else {
				out = append(out, box{area.x + at, area.y, long, thick})
			}
			at += long
		}
		if area.w >= area.h {
			area.x, area.w = area.x+thick, max(area.w-thick, 0)
		} else {
			area.y, area.h = area.y+thick, max(area.h-thick, 0)
		}
		start = end
	}
	return out
}

// worst is the largest ratio of the sides in a row of rectangles.
func worst(row []treeNode, scale, sum, side float64) float64 {
	if sum <= 0 || side <= 0 {
		return 0
	}
	thick, ratio := sum/side, 0.0
	for _, n := range row {
		if long := float64(n.Bytes) * scale / thick; long > 0 {
			ratio = max(ratio, long/thick, thick/long)
		}
	}
	return ratio
}
