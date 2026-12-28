package web

import (
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

// snapshotUsageRow is one snapshot in the table below its chart.
type snapshotUsageRow struct {
	When    timeView
	URL     string
	Expired bool
	Git     string
	LFS     string
	GitOwn  string
	LFSOwn  string
	// Freed says in words when retention takes the first part of it.
	Freed string
}

type storageRepoView struct {
	Measured bool
	At       timeView
	Org      string
	OrgURL   string
	Tiles    []tile
	LFS      bool
	// Split is the bar of what the repository holds; Parts the same as a
	// table.
	Split template.HTML
	Parts []legendItem
	Trend trendView
	// Own and Referenced are the charts of the snapshots on this page.
	Own        template.HTML
	Referenced template.HTML
	Snapshots  []snapshotUsageRow
	// Logged is how many snapshots there are, Shown how many of them, the
	// newest, were measured.
	Logged, Shown int
	Unattributed  bool
	Pager         pagerView
}

func (h *Handler) storageRepo(w http.ResponseWriter, r *http.Request, rc *repoCtx) {
	ctx := r.Context()
	fail := func(err error) { h.internal(w, r, "read storage usage of a repository", err) }
	owner, _, _ := strings.Cut(rc.row.FullName, "/")
	v := storageRepoView{Org: owner, OrgURL: orgPath(strings.ToLower(owner))}
	usage, ok, err := h.state.RepoUsage(ctx, rc.row.ID)
	if err != nil {
		fail(err)
		return
	}
	if v.Measured = ok; ok {
		storage, _, err := h.state.Storage(ctx)
		if err != nil {
			fail(err)
			return
		}
		history, err := h.state.RepoUsageHistory(ctx, rc.row.ID)
		if err != nil {
			fail(err)
			return
		}
		n := pageParam(r, maxStoragePage)
		snaps, err := h.state.SnapshotUsages(ctx, rc.row.ID, (n-1)*storageRows, storageRows+1)
		if err != nil {
			fail(err)
			return
		}
		snaps, v.Pager = pageOf(snaps, rc.links.Storage(), n)
		h.describeUsage(&v, usage, history)
		h.describeSnapshots(&v, rc.links, snaps, storage.Retention)
		v.Shown = min((n-1)*storageRows+len(snaps), usage.Snapshots)
	}
	h.render(w, r, http.StatusOK, "storage_repo", page{
		Title: "Storage · " + rc.row.FullName, Repo: rc.head(), Tab: "storage", Data: v,
	})
}

func (h *Handler) describeUsage(v *storageRepoView, u state.RepoUsage, history []state.UsageSample) {
	v.At, v.LFS = h.when(u.MeasuredAt), h.lfs || u.LFS > 0
	v.Logged, v.Unattributed = u.Snapshots, u.Unattributed
	v.Tiles = tiles(u.UsageBytes, v.LFS)
	parts := []segment{
		{liveSeries.Class, liveSeries.Name, u.GitLive},
		{retainedSeries.Class, retainedSeries.Name, u.GitRetained},
		{lfsSeries.Class, "Live Git LFS", u.LFS - u.LFSRetained},
		{"s-lfs-retained", "Retained Git LFS", u.LFSRetained},
		{otherSeries.Class, otherSeries.Name, u.GitOther},
	}
	if !v.LFS {
		parts = append(parts[:2:2], parts[4])
	}
	if u.Archive > 0 {
		parts = append(parts, segment{archiveSeries.Class, "Issues, pull requests and releases", u.Archive - u.ArchiveRetained},
			segment{"s-archive-retained", "Superseded or deleted issues, pull requests and releases", u.ArchiveRetained})
	}
	v.Split = barChart(describe(parts), parts, max(u.Total(), 1), 0, 28)
	for _, p := range parts {
		v.Parts = append(v.Parts, legendItem{Class: p.Class, Name: p.Name, Size: humanSize(p.Bytes)})
	}
	if u.LFSShared > 0 {
		v.Parts = append(v.Parts, legendItem{
			Name: "Shared Git LFS", Size: humanSize(u.LFSShared), Note: "part of the above that other repositories reference too; it is stored once",
		})
	}
	v.Trend = trendOf("Storage used by this repository by day", history, v.LFS)
}

func (h *Handler) describeSnapshots(v *storageRepoView, l links, snaps []state.SnapshotUsage, retention time.Duration) {
	if len(snaps) == 0 {
		return
	}
	var own, referenced []column
	freeable := false
	for _, n := range snaps {
		row := snapshotUsageRow{When: h.when(n.TakenAt), URL: l.Snapshot(n.TakenAt), Expired: n.Expired}
		when := row.When.Abs
		if n.Expired || v.Unattributed {
			title := when + ": expired"
			if !n.Expired {
				title = when + ": not attributed"
			}
			own, referenced = append(own, column{Title: title}), append(referenced, column{Title: title})
			v.Snapshots = append(v.Snapshots, row)
			continue
		}
		row.Git, row.LFS = humanSize(n.Git), humanSize(n.LFS)
		row.GitOwn, row.LFSOwn = humanSize(n.GitOwn), humanSize(n.LFSOwn)
		row.Freed = h.freed(n, retention)
		freeable = freeable || n.GitOwn+n.LFSOwn > 0
		ownParts := []segment{{retainedSeries.Class, "Git", n.GitOwn}, {lfsSeries.Class, "Git LFS", n.LFSOwn}}
		allParts := []segment{{liveSeries.Class, "Git", n.Git}, {lfsSeries.Class, "Git LFS", n.LFS}}
		own = append(own, column{Title: when + ": " + describe(ownParts) + " held by it alone", Segments: ownParts})
		referenced = append(referenced, column{Title: when + ": " + describe(allParts) + " referenced", Segments: allParts})
		v.Snapshots = append(v.Snapshots, row)
	}
	if v.Unattributed {
		return
	}
	oldest, newest := snaps[len(snaps)-1].TakenAt.Format(time.DateOnly), snaps[0].TakenAt.Format(time.DateOnly)
	if freeable {
		v.Own = columnChart("What each snapshot alone holds; the figures are in the table below", own, oldest, newest)
	}
	v.Referenced = columnChart("What each snapshot references; the figures are in the table below", referenced, oldest, newest)
}

// freed says when retention begins to take a snapshot apart. Everything it
// alone holds was archived when the next one was taken, and goes then.
func (h *Handler) freed(n state.SnapshotUsage, retention time.Duration) string {
	if n.ArchivedAt.IsZero() {
		return "never: upstream still has all of it"
	}
	if retention <= 0 {
		return "never: retention is forever"
	}
	at := n.ArchivedAt.Add(retention)
	left := at.Sub(h.clock.Now())
	day := at.UTC().Format(time.DateOnly)
	switch days := int(left / (24 * time.Hour)); {
	case left < 0:
		return "at the next retention pass"
	case days == 0:
		return "after " + day + ", within a day"
	case days == 1:
		return "after " + day + ", in 1 day"
	default:
		return fmt.Sprintf("after %s, in %d days", day, days)
	}
}
