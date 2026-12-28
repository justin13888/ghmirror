package web

import (
	"context"
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

// legendItem is a part of a chart: in a legend its colour and name, in the
// table of the chart's figures also its size.
type legendItem struct{ Class, Name, Size, Note string }

// trendView is a chart over time with the table of the same figures.
type trendView struct {
	// Chart is empty while there is only one day.
	Chart  template.HTML
	Legend []legendItem
	Rows   []trendRow
	LFS    bool
	// Archive: there was something of issues, pull requests and releases.
	Archive bool
}

type trendRow struct {
	Day                                        string
	Live, Retained, LFS, Other, Archive, Total string
}

type meterView struct {
	Title string
	Chart template.HTML
	Parts []legendItem
	Notes []string
	Alert string
}

type tile struct{ Name, Value, Note string }

// storageRow is an organisation or a repository in a table by size.
type storageRow struct {
	Name, URL string
	Status    state.Status
	Repos     int
	// Live to Archive are what Bar shows, Total their sum.
	Live, Retained, LFS, Other, Archive, Total string
	Shared                                     string
	Bar, Spark                                 template.HTML
	// Change is what the trend comes to.
	Change string
}

func tiles(b state.UsageBytes, lfs bool) []tile {
	const everything = "on disk, everything counted"
	kept := tile{"Retained", humanSize(b.GitRetained + b.LFSRetained + b.ArchiveRetained), "discarded upstream, kept until retention removes it"}
	if !lfs && b.Archive == 0 {
		return []tile{{"In use", humanSize(b.Total()), everything}, {"Live", humanSize(b.GitLive), "what upstream has now"}, kept}
	}
	out := []tile{{"In use", humanSize(b.Total()), everything}, {"Git", humanSize(b.Git()), "of it retained " + humanSize(b.GitRetained)}}
	if lfs {
		out = append(out, tile{"Git LFS", humanSize(b.LFS), "of it retained " + humanSize(b.LFSRetained)})
	}
	if b.Archive > 0 {
		out = append(out, tile{archiveSeries.Name, humanSize(b.Archive), "of it retained " + humanSize(b.ArchiveRetained)})
	}
	return append(out, kept)
}

// usageLegend names the parts a chart by size can have.
func usageLegend(lfs, archived bool) []legendItem {
	var out []legendItem
	for _, s := range usageSeries {
		if (s.Class != lfsSeries.Class || lfs) && (s.Class != archiveSeries.Class || archived) {
			out = append(out, legendItem{Class: s.Class, Name: s.Name})
		}
	}
	return out
}

func usageRow(b state.UsageBytes, largest int64) storageRow {
	parts := segmentsOf(b)
	return storageRow{
		Live: humanSize(b.GitLive), Retained: humanSize(b.GitRetained), LFS: humanSize(b.LFS), Other: humanSize(b.GitOther),
		Archive: humanSize(b.Archive), Total: humanSize(b.Total()),
		Bar: barChart(describe(parts), parts, max(largest, 1), 0, 12),
	}
}

// repoRows describes repositories, which come the largest first.
func (h *Handler) repoRows(ctx context.Context, repos []state.MeasuredRepo) ([]storageRow, error) {
	var out []storageRow
	for _, m := range repos {
		row := usageRow(m.Usage.UsageBytes, repos[0].Usage.Total())
		row.Name, row.Status, row.URL = m.FullName, m.Status, repoLinks(m.Repo).Storage()
		if m.Usage.LFSShared > 0 {
			row.Shared = humanSize(m.Usage.LFSShared)
		}
		history, err := h.state.RepoUsageHistory(ctx, m.ID)
		if err != nil {
			return nil, err
		}
		if history = lastDays(history, 30); len(history) > 1 {
			row.Change, _, _ = strings.Cut(change(history), " in ")
			row.Spark = sparkline(change(history), thin(history, sparkPoints))
		}
		out = append(out, row)
	}
	return out, nil
}

// repoLinks addresses a repository whose name may have gone to another one.
func repoLinks(r state.Repo) links { return newLinks(r, !r.Status.Syncable()) }

// lastDays returns the samples up to so many days older than the newest.
func lastDays(samples []state.UsageSample, days int) []state.UsageSample {
	for i, s := range samples {
		if samples[len(samples)-1].Day.Sub(s.Day) <= time.Duration(days)*24*time.Hour {
			return samples[i:]
		}
	}
	return nil
}

func change(samples []state.UsageSample) string {
	first, last := samples[0], samples[len(samples)-1]
	days := int(last.Day.Sub(first.Day) / (24 * time.Hour))
	span := fmt.Sprintf(" in %d days", days)
	if days == 1 {
		span = " in a day"
	}
	switch d := last.Total() - first.Total(); {
	case d > 0:
		return "+" + humanSize(d) + span
	case d < 0:
		return "−" + humanSize(-d) + span
	}
	return "no change" + span
}

func trendOf(label string, history []state.UsageSample, lfs bool) trendView {
	samples := thin(history, maxTrendPoints)
	v := trendView{LFS: lfs}
	for _, s := range samples {
		v.Archive = v.Archive || s.Archive > 0
	}
	v.Legend = usageLegend(lfs, v.Archive)
	if len(samples) > 1 {
		v.Chart = trendChart(label+": "+change(history), samples, usageSeries)
	}
	for i := len(samples) - 1; i >= 0; i-- {
		s := samples[i]
		v.Rows = append(v.Rows, trendRow{
			Day: s.Day.Format(time.DateOnly), Live: humanSize(s.GitLive), Retained: humanSize(s.GitRetained),
			LFS: humanSize(s.LFS), Other: humanSize(s.GitOther), Archive: humanSize(s.Archive), Total: humanSize(s.Total()),
		})
	}
	return v
}

// volumeMeter shows what a volume is filled with and where fetching pauses.
func volumeMeter(v state.StorageVolume, b state.UsageBytes, several bool) meterView {
	out := meterView{Title: "Volume"}
	used := max(v.Total-v.Free, 0)
	var parts []segment
	rest := used
	take := func(s series) {
		n := min(s.bytes(b), rest) // the volume is measured more often
		rest -= n
		parts = append(parts, segment{s.Class, s.Name, n})
	}
	pauses := "fetching pauses"
	if v.Git {
		take(liveSeries)
		take(retainedSeries)
	}
	if v.LFS {
		take(lfsSeries)
	}
	if v.Git {
		take(otherSeries)
		take(archiveSeries) // under the same data directory
	}
	if several {
		out.Title = "Volume of the repositories"
		if !v.Git {
			out.Title, pauses = "Volume of the Git LFS objects", "fetching Git LFS objects pauses"
		}
	}
	parts = append(parts, segment{"s-foreign", "Not measured, or not ghmirror's", rest}, segment{"s-free", "Free", v.Free})
	for _, p := range parts {
		if p.Bytes > 0 || p.Class == "s-free" {
			out.Parts = append(out.Parts, legendItem{Class: p.Class, Name: p.Name, Size: humanSize(p.Bytes)})
		}
	}
	if v.MinFree > 0 {
		out.Parts = append(out.Parts, legendItem{Name: "Minimum to keep free, from the line on", Size: humanSize(v.MinFree)})
	}
	out.Chart = barChart(fmt.Sprintf("%s used of %s: %s", humanSize(used), humanSize(v.Total), describe(parts)), parts, v.Total, v.Total-v.MinFree, 28)
	out.Notes = []string{fmt.Sprintf("%s used, %s free of %s.", humanSize(used), humanSize(v.Free), humanSize(v.Total))}
	switch {
	case v.MinFree <= 0:
	case v.Free < v.MinFree:
		out.Alert = fmt.Sprintf("Below the minimum of %s free: %s until there is more.", humanSize(v.MinFree), pauses)
	default:
		out.Notes = append(out.Notes, fmt.Sprintf("At the line, with less than %s free, %s: that is %s from now.", humanSize(v.MinFree), pauses, humanSize(v.Free-v.MinFree)))
	}
	return out
}

func budgetMeter(used, limit int64) meterView {
	parts := []segment{{lfsSeries.Class, "Stored", used}, {"s-free", "Left", max(limit-used, 0)}}
	v := meterView{
		Title: "Git LFS budget",
		Chart: barChart(fmt.Sprintf("%s stored of %s", humanSize(used), humanSize(limit)), parts, max(limit, used), 0, 28),
		Notes: []string{fmt.Sprintf("%s of %s used (%.0f%%). Objects that do not fit wait; none is removed for others.", humanSize(used), humanSize(limit), 100*float64(used)/float64(limit))},
	}
	for _, p := range parts {
		v.Parts = append(v.Parts, legendItem{Class: p.Class, Name: p.Name, Size: humanSize(p.Bytes)})
	}
	return v
}
