package web

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/url"

	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// storageRows is the length of one page of a table of organisations,
	// repositories or snapshots, and maxStoragePage bounds ?page= on them.
	storageRows    = 50
	maxStoragePage = 10000
	// largestRepos is how many repositories the overview lists.
	largestRepos = 10
	// treemapOrgs and treemapRepos bound the treemap.
	treemapOrgs  = 12
	treemapRepos = 60
	sparkPoints  = 30
)

// storagePath is the overview; an organisation's page is below it.
const storagePath = "/-/storage"

func orgPath(org string) string { return storagePath + "/" + url.PathEscape(org) }

type cellRow struct{ Name, URL, Size string }

type storageView struct {
	Measured bool
	At       timeView
	Waiting  int
	Tiles    []tile
	Meters   []meterView
	Treemaps []template.HTML
	Cells    []cellRow
	Trend    trendView
	Largest  []storageRow
	Orgs     []storageRow
	LFS      bool
	// Archive: there is something of issues, pull requests and releases.
	Archive bool
	Legend  []legendItem
	Pager   pagerView
}

type pagerView struct {
	Page             int
	PrevURL, NextURL string
}

// pageOf cuts a table to one page. rows were asked for with one more than fit.
func pageOf[T any](rows []T, u string, n int) ([]T, pagerView) {
	v := pagerView{Page: n}
	if n > 1 {
		v.PrevURL = paged(u, n-1)
	}
	if len(rows) > storageRows {
		rows = rows[:storageRows]
		if n < maxStoragePage {
			v.NextURL = paged(u, n+1)
		}
	}
	return rows, v
}

func (h *Handler) storage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	view, err := h.storageOverview(ctx, pageParam(r, maxStoragePage))
	if err != nil {
		h.internal(w, r, "read storage usage", err)
		return
	}
	h.render(w, r, http.StatusOK, "storage", page{Title: "Storage", Data: view})
}

func (h *Handler) storageOverview(ctx context.Context, n int) (v storageView, err error) {
	history, err := h.state.UsageHistory(ctx)
	if err != nil {
		return v, err
	}
	var measured int
	if measured, v.Waiting, err = h.state.CountMeasured(ctx, ""); err != nil {
		return v, err
	}
	storage, known, err := h.state.Storage(ctx)
	if err != nil {
		return v, err
	}
	var now state.UsageBytes
	if len(history) > 0 {
		now = history[len(history)-1].UsageBytes
	}
	v.Measured = measured > 0 && len(history) > 0
	v.LFS, v.Archive = storage.LFS || now.LFS > 0, now.Archive > 0
	v.Legend = usageLegend(v.LFS, v.Archive)
	if known {
		for _, vol := range storage.Volumes {
			v.Meters = append(v.Meters, volumeMeter(vol, now, len(storage.Volumes) > 1))
		}
		if storage.LFS && storage.LFSMaxTotal > 0 {
			v.Meters = append(v.Meters, budgetMeter(now.LFS, storage.LFSMaxTotal))
		}
	}
	if !v.Measured {
		return v, nil
	}
	v.Tiles = tiles(now, v.LFS)
	v.Trend = trendOf("Storage used by day", history, v.LFS)
	orgs, err := h.state.UsageByOrg(ctx)
	if err != nil {
		return v, err
	}
	repos, err := h.state.MeasuredRepos(ctx, "", 0, treemapRepos)
	if err != nil {
		return v, err
	}
	from := min((n-1)*storageRows, len(orgs))
	orgPage, pager := pageOf(orgs[from:], storagePath, n)
	v.Pager = pager
	names, err := h.orgNames(ctx, orgPage, orgs[:min(treemapOrgs, len(orgs))])
	if err != nil {
		return v, err
	}
	nodes := treeOf(orgs, repos, names)
	const label = "Storage by organisation and repository; the same figures are in the table below"
	v.Treemaps = []template.HTML{treemap("wide", label, nodes, 760, 420), treemap("narrow", label, nodes, 330, 520)}
	v.Cells = cellRows(nodes)
	if v.Largest, err = h.repoRows(ctx, repos[:min(largestRepos, len(repos))]); err != nil {
		return v, err
	}
	for _, o := range orgPage {
		row := usageRow(o.UsageBytes, orgs[0].Total())
		row.Name, row.URL, row.Repos = names[o.Org], orgPath(o.Org), o.Repos
		v.Orgs = append(v.Orgs, row)
	}
	return v, nil
}

// orgNames returns the names as GitHub writes them, by the lower case one that
// figures are kept under.
func (h *Handler) orgNames(ctx context.Context, lists ...[]state.OrgUsage) (map[string]string, error) {
	names := map[string]string{}
	for _, orgs := range lists {
		for _, o := range orgs {
			name, err := h.state.OrgName(ctx, o.Org)
			if errors.Is(err, state.ErrNotFound) {
				name = o.Org // its repositories were removed since
			} else if err != nil {
				return nil, err
			}
			names[o.Org] = name
		}
	}
	return names, nil
}

// treeOf makes the treemap of the largest organisations and of those of the
// largest repositories that are theirs.
func treeOf(orgs []state.OrgUsage, repos []state.MeasuredRepo, names map[string]string) []treeNode {
	children := map[string][]treeNode{}
	for _, m := range repos {
		owner, name := splitName(m.FullName)
		children[owner] = append(children[owner], treeNode{Name: name, URL: repoLinks(m.Repo).Storage(), Bytes: m.Usage.Total()})
	}
	var out []treeNode
	rest := treeNode{Name: "other organisations", Rest: true}
	for i, o := range orgs {
		if i >= treemapOrgs {
			rest.Bytes += o.Total()
			continue
		}
		node := treeNode{Name: names[o.Org], URL: orgPath(o.Org), Children: children[o.Org]}
		for _, c := range node.Children {
			node.Bytes += c.Bytes
		}
		// Less than nothing is left when repositories share LFS objects.
		if left := o.Total() - node.Bytes; left > 0 {
			node.Children = append(node.Children, treeNode{Name: "other repositories", URL: node.URL, Bytes: left, Rest: true})
			node.Bytes = o.Total()
		}
		out = append(out, node)
	}
	if rest.Bytes > 0 {
		out = append(out, rest)
	}
	return out
}

func cellRows(nodes []treeNode) []cellRow {
	var out []cellRow
	for _, n := range nodes {
		if len(n.Children) == 0 {
			out = append(out, cellRow{n.Name, n.URL, humanSize(n.Bytes)})
		}
		for _, c := range n.Children {
			out = append(out, cellRow{n.Name + "/" + c.Name, c.URL, humanSize(c.Bytes)})
		}
	}
	return out
}
