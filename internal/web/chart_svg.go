package web

import (
	"fmt"
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

// The charts are SVG drawn here, inside the page: the Content-Security-Policy
// allows no script and no style attribute, so what a chart looks like is up to
// classes in the stylesheet, and pointing at a mark shows its <title>.
// Positions across are percentages and everything else pixels, so a chart
// takes the width there is and its text keeps its size.

// series is one of the parts the charts split sizes into. Its class gives the
// colour, the same in every chart.
type series struct {
	Class string
	Name  string
	bytes func(state.UsageBytes) int64
}

var (
	liveSeries     = series{"s-live", "Live git history", func(b state.UsageBytes) int64 { return b.GitLive }}
	retainedSeries = series{"s-retained", "Retained git history", func(b state.UsageBytes) int64 { return b.GitRetained }}
	lfsSeries      = series{"s-lfs", "Git LFS", func(b state.UsageBytes) int64 { return b.LFS }}
	otherSeries    = series{"s-other", "Git overhead", func(b state.UsageBytes) int64 { return b.GitOther }}
	archiveSeries  = series{"s-archive", "Issues, pull requests, releases", func(b state.UsageBytes) int64 { return b.Archive }}
	usageSeries    = []series{liveSeries, retainedSeries, lfsSeries, otherSeries, archiveSeries}
)

// svgWriter builds SVG. Text goes in through text and title only, which
// escape it.
type svgWriter struct{ strings.Builder }

func (w *svgWriter) add(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func (w *svgWriter) open(class, label string, height int) {
	w.add(`<svg class="chart %s" role="img" aria-label="%s" width="100%%" height="%d">`, class, template.HTMLEscapeString(label), height)
}

func (w *svgWriter) title(s string) { w.add("<title>%s</title>", template.HTMLEscapeString(s)) }

func (w *svgWriter) text(class, x string, y int, anchor, s string) {
	w.add(`<text class="%s" x="%s" y="%d" text-anchor="%s">%s</text>`, class, x, y, anchor, template.HTMLEscapeString(s))
}

func (w *svgWriter) done() template.HTML {
	w.add("</svg>")
	return template.HTML(w.String()) //nolint:gosec // G203: every text in it is escaped by title, text or open
}

func percent(part, whole float64) string {
	if whole <= 0 {
		return "0%"
	}
	return strconv.FormatFloat(100*part/whole, 'f', 3, 64) + "%"
}

// segment is one part of a bar.
type segment struct {
	Class string
	Name  string
	Bytes int64
}

func segmentsOf(b state.UsageBytes) []segment {
	var out []segment
	for _, s := range usageSeries {
		out = append(out, segment{s.Class, s.Name, s.bytes(b)})
	}
	return out
}

// barChart is one bar made of parts, as long as whole. A mark above zero puts
// a line there.
func barChart(label string, segments []segment, whole, mark int64, height int) template.HTML {
	var w svgWriter
	w.open("bar", label, height)
	at := int64(0)
	for _, s := range segments {
		if s.Bytes <= 0 {
			continue
		}
		w.add(`<rect class="%s" x="%s" width="%s" y="0" height="100%%">`, s.Class, percent(float64(at), float64(whole)), percent(float64(s.Bytes), float64(whole)))
		w.title(s.Name + ": " + humanSize(s.Bytes))
		w.add("</rect>")
		at += s.Bytes
	}
	if mark > 0 {
		x := percent(float64(mark), float64(whole))
		w.add(`<line class="mark" x1="%s" x2="%s" y1="0" y2="100%%"/>`, x, x)
	}
	return w.done()
}

// describe puts the parts of a size in words, for who does not see the chart.
func describe(segments []segment) string {
	var parts []string
	for _, s := range segments {
		if s.Bytes > 0 {
			parts = append(parts, s.Name+" "+humanSize(s.Bytes))
		}
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, ", ")
}

// axisTop returns the end of an axis that shows sizes up to most, and the
// distance of its at most four lines: a power of two, so that they are round.
func axisTop(most int64) (top, step float64) {
	step = 1
	for step*4 < float64(most) {
		step *= 2
	}
	return step * math.Max(math.Ceil(float64(most)/step), 1), step
}

func (w *svgWriter) grid(top, step float64, plotTop, plotHeight int) {
	for v := 0.0; v <= top; v += step {
		y := plotTop + plotHeight - int(math.Round(v/top*float64(plotHeight)))
		w.add(`<line class="grid" x1="0" x2="100%%" y1="%d" y2="%d"/>`, y, y)
	}
}

// openPlot starts a chart with an axis: the sizes stand beside the plot, in a
// drawing of their own, because a column of fixed width next to one of
// variable width is a matter of the page's layout.
func (w *svgWriter) openPlot(class, label string, height, plotHeight int, top, step float64) {
	w.add(`<div class="plot"><svg class="axis" aria-hidden="true" width="60" height="%d">`, height)
	for v := 0.0; v <= top; v += step {
		y := chartTop + plotHeight - int(math.Round(v/top*float64(plotHeight)))
		w.text("tick", "54", y+4, "end", strings.Replace(humanSize(int64(v)), ".0 ", " ", 1))
	}
	w.add("</svg>")
	w.open(class, label, height)
	w.grid(top, step, chartTop, plotHeight)
}

func (w *svgWriter) donePlot() template.HTML {
	w.add("</svg></div>")
	return template.HTML(w.String()) //nolint:gosec // G203: every text in it is escaped by title, text or open
}

const (
	trendHeight = 200
	chartTop    = 18
	chartFoot   = 22
	// maxTrendPoints bounds the points of a chart and the rows of its table.
	maxTrendPoints = 60
)

// thin keeps at most limit samples, evenly spread, always the first and the
// newest.
func thin(samples []state.UsageSample, limit int) []state.UsageSample {
	if len(samples) <= limit {
		return samples
	}
	out := make([]state.UsageSample, 0, limit)
	for i := range limit {
		out = append(out, samples[i*(len(samples)-1)/(limit-1)])
	}
	return out
}

// trendChart shows the parts of a size over time, on top of one another.
func trendChart(label string, samples []state.UsageSample, parts []series) template.HTML {
	const plot, width = trendHeight - chartTop - chartFoot, 1000
	var most int64
	for _, s := range samples {
		most = max(most, s.Total())
	}
	top, step := axisTop(most)
	first, last := samples[0].Day, samples[len(samples)-1].Day
	x := func(t time.Time) float64 {
		return width * float64(t.Sub(first)) / math.Max(float64(last.Sub(first)), 1)
	}
	var w svgWriter
	w.openPlot("trend", label, trendHeight, plot, top, step)
	w.add(`<svg x="0" y="%d" width="100%%" height="%d" viewBox="0 0 %d %d" preserveAspectRatio="none">`, chartTop, plot, width, plot)
	below := make([]int64, len(samples))
	for _, p := range parts {
		// Forth along the upper edge and back along the lower one.
		points := make([]string, 2*len(samples))
		shown := false
		for i, s := range samples {
			at := func(v int64) string { return fmt.Sprintf("%.1f,%.1f", x(s.Day), plot-float64(v)/top*plot) }
			points[len(points)-1-i] = at(below[i])
			n := p.bytes(s.UsageBytes)
			below[i] += n
			points[i] = at(below[i])
			shown = shown || n > 0
		}
		if shown {
			w.add(`<polygon class="%s" points="%s"/>`, p.Class, strings.Join(points, " "))
		}
	}
	w.add("</svg>")
	for i, s := range samples {
		from, to := 0.0, float64(width)
		if i > 0 {
			from = (x(samples[i-1].Day) + x(s.Day)) / 2
		}
		if i < len(samples)-1 {
			to = (x(s.Day) + x(samples[i+1].Day)) / 2
		}
		w.add(`<rect class="hit" x="%s" width="%s" y="%d" height="%d">`, percent(from, width), percent(to-from, width), chartTop, plot)
		w.title(s.Day.Format(time.DateOnly) + ": " + humanSize(s.Total()) + " (" + describe(segmentsOf(s.UsageBytes)) + ")")
		w.add("</rect>")
	}
	w.text("tick", "0", trendHeight-6, "start", first.Format(time.DateOnly))
	w.text("tick", "100%", trendHeight-6, "end", last.Format(time.DateOnly))
	return w.donePlot()
}

// sparkline is a trend without axes, for a table row.
func sparkline(label string, samples []state.UsageSample) template.HTML {
	var least, most int64 = math.MaxInt64, 0
	for _, s := range samples {
		least, most = min(least, s.Total()), max(most, s.Total())
	}
	var w svgWriter
	w.add(`<svg class="chart spark" role="img" aria-label="%s" width="96" height="24" viewBox="0 0 96 24">`, template.HTMLEscapeString(label))
	w.title(label)
	first, last := samples[0].Day, samples[len(samples)-1].Day
	var points []string
	for _, s := range samples {
		y := 12.0 // a flat line runs through the middle
		if most > least {
			y = 22 - 20*float64(s.Total()-least)/float64(most-least)
		}
		points = append(points, fmt.Sprintf("%.1f,%.1f", 2+92*float64(s.Day.Sub(first))/math.Max(float64(last.Sub(first)), 1), y))
	}
	w.add(`<polyline points="%s"/>`, strings.Join(points, " "))
	return w.done()
}

// column is one snapshot in columnChart.
type column struct {
	Title    string
	Segments []segment
}

const columnHeight = 150

// columnChart shows a bar per snapshot, the first of columns at the right:
// they come newest first.
func columnChart(label string, columns []column, oldest, newest string) template.HTML {
	const plot = columnHeight - chartTop - chartFoot
	var most int64
	for _, c := range columns {
		var sum int64
		for _, s := range c.Segments {
			sum += s.Bytes
		}
		most = max(most, sum)
	}
	top, step := axisTop(most)
	var w svgWriter
	w.openPlot("columns", label, columnHeight, plot, top, step)
	n := float64(len(columns))
	for i, c := range columns {
		w.add(`<svg x="%s" y="%d" width="%s" height="%d">`, percent(n-1-float64(i), n), chartTop, percent(1, n), plot)
		at := float64(plot)
		for _, s := range c.Segments {
			if s.Bytes <= 0 {
				continue
			}
			h := math.Max(float64(s.Bytes)/top*plot, 1) // whatever there is can be seen
			at -= h
			// Few bars would be wide blocks: they get a width of their own.
			across := `x="10%" width="80%"`
			if len(columns) <= 12 {
				across = `x="50%" width="24" transform="translate(-12)"`
			}
			w.add(`<rect class="%s" %s y="%.1f" height="%.1f"/>`, s.Class, across, at, h)
		}
		w.add(`<rect class="hit" width="100%%" height="100%%">`)
		w.title(c.Title)
		w.add("</rect></svg>")
	}
	w.text("tick", "0", columnHeight-6, "start", oldest)
	if len(columns) > 1 {
		w.text("tick", "100%", columnHeight-6, "end", newest)
	}
	return w.donePlot()
}
