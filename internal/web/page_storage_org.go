package web

import (
	"errors"
	"net/http"

	"github.com/justin13888/ghmirror/internal/state"
)

type storageOrgView struct {
	Org     string
	Back    string
	Waiting int
	Tiles   []tile
	Trend   trendView
	Repos   []storageRow
	LFS     bool
	// Archive: there is something of issues, pull requests and releases.
	Archive bool
	Legend  []legendItem
	Pager   pagerView
}

func (h *Handler) storageOrg(w http.ResponseWriter, r *http.Request, org string) {
	ctx := r.Context()
	fail := func(err error) { h.internal(w, r, "read storage usage of an organisation", err) }
	name, err := h.state.OrgName(ctx, org)
	if errors.Is(err, state.ErrNotFound) {
		h.fail(w, r, http.StatusNotFound, "Organisation not found", "No repository of that owner is known here.")
		return
	}
	if err != nil {
		fail(err)
		return
	}
	n := pageParam(r, maxStoragePage)
	v := storageOrgView{Org: name, Back: storagePath}
	if _, v.Waiting, err = h.state.CountMeasured(ctx, org); err != nil {
		fail(err)
		return
	}
	history, err := h.state.OrgUsageHistory(ctx, org)
	if err != nil {
		fail(err)
		return
	}
	repos, err := h.state.MeasuredRepos(ctx, org, (n-1)*storageRows, storageRows+1)
	if err != nil {
		fail(err)
		return
	}
	repos, v.Pager = pageOf(repos, orgPath(org), n)
	if v.Repos, err = h.repoRows(ctx, repos); err != nil {
		fail(err)
		return
	}
	if len(history) > 0 {
		now := history[len(history)-1].UsageBytes
		v.LFS, v.Archive = h.lfs || now.LFS > 0, now.Archive > 0
		v.Legend = usageLegend(v.LFS, v.Archive)
		v.Tiles, v.Trend = tiles(now, v.LFS), trendOf("Storage used by "+name+" by day", history, v.LFS)
	}
	h.render(w, r, http.StatusOK, "storage_org", page{Title: "Storage · " + name, Data: v})
}
