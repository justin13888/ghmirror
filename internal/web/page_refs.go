package web

import (
	"net/http"
	"strings"

	"github.com/justin13888/ghmirror/internal/mirror"
)

// maxRefsShown bounds each of the two lists on the refs page.
const maxRefsShown = 2000

type refRow struct {
	Name    string
	SHA     string
	TreeURL string
	LogURL  string
	Subject string
	When    timeView
}

type refList struct {
	Title     string
	Rows      []refRow
	Truncated bool
}

type refsView struct {
	Lists []refList
}

func (h *Handler) refRows(l links, infos []mirror.RefInfo) ([]refRow, bool) {
	truncated := len(infos) > maxRefsShown
	if truncated {
		infos = infos[:maxRefsShown]
	}
	rows := make([]refRow, 0, len(infos))
	for _, info := range infos {
		row := refRow{Name: info.Name, SHA: info.OID, Subject: info.Subject, When: h.when(info.Time)}
		if info.Commit != "" {
			// By name, so the links follow the ref as it moves.
			row.TreeURL, row.LogURL = l.Tree(info.Name, ""), l.Commits(info.Name)
		}
		rows = append(rows, row)
	}
	return rows, truncated
}

func (h *Handler) refs(w http.ResponseWriter, r *http.Request, rc *repoCtx) {
	ctx := r.Context()
	branches, err := rc.repo.Branches(ctx)
	if err != nil {
		h.gitErr(w, r, "list branches", err)
		return
	}
	tags, err := rc.repo.Tags(ctx)
	if err != nil {
		h.gitErr(w, r, "list tags", err)
		return
	}
	var view refsView
	for _, list := range []struct {
		title string
		infos []mirror.RefInfo
	}{{"Branches", branches}, {"Tags", tags}} {
		rows, truncated := h.refRows(rc.links, list.infos)
		view.Lists = append(view.Lists, refList{Title: list.title, Rows: rows, Truncated: truncated})
	}
	h.render(w, r, http.StatusOK, "refs", page{
		Title: "Refs · " + rc.row.FullName, Repo: rc.head(), Tab: "refs", Data: view,
	})
}

// shortRef drops "refs/heads/" and marks tags, for display.
func shortRef(ref string) string {
	if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return name
	}
	if name, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return "tag " + name
	}
	return ref
}
