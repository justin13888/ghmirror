package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/justin13888/ghmirror/internal/mirror"
)

type summaryView struct {
	CloneURL  string
	LastSync  timeView
	LastError string
	// Empty is true when the mirror has no commits.
	Empty  bool
	Tree   *treeView
	Latest *commitRow
	LFS    *lfsView
}

// summary is the repository's front page: how to clone it, its newest
// commit, the top directory of the default branch and its README.
func (h *Handler) summary(w http.ResponseWriter, r *http.Request, rc *repoCtx) {
	if rc.repo == nil {
		// The repository exists; there is just nothing in it to show.
		h.noData(w, r, rc, http.StatusOK)
		return
	}
	ctx := r.Context()
	view := summaryView{
		CloneURL: rc.links.Clone(h.publicURL),
		LastSync: h.when(rc.row.LastSuccessAt), LastError: truncate(rc.row.LastError, maxErrorShown),
	}
	objects, err := h.state.LFSOfRepo(ctx, rc.row.ID)
	if err != nil {
		h.internal(w, r, "count LFS objects", err)
		return
	}
	view.LFS = newLFSView(objects)
	rev, err := rc.repo.DefaultRev(ctx)
	switch {
	case errors.Is(err, mirror.ErrEmptyRepo):
		view.Empty = true
	case err != nil:
		h.gitErr(w, r, "resolve default branch", err)
		return
	default:
		tree, err := h.buildTree(ctx, rc, rev, "")
		if err != nil {
			h.gitErr(w, r, "list tree", err)
			return
		}
		view.Tree = &tree
		log, err := rc.repo.Log(ctx, rev.OID, 0, 1)
		if err != nil {
			h.gitErr(w, r, "read log", err)
			return
		}
		if len(log) > 0 {
			row := h.commitRow(rc.links, log[0])
			view.Latest = &row
		}
	}
	h.render(w, r, http.StatusOK, "summary", page{Title: rc.row.FullName, Repo: rc.head(), Tab: "code", Data: view})
}

// shellQuote makes s one word of a POSIX shell command. Ref names may
// hold characters a shell acts on, and the pages print commands meant to
// be pasted into one.
func shellQuote(s string) string {
	safe := s != ""
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '-', c == '/', c == ':', c == '~', c == '%', c == '+', c == '=', c == '@':
		default:
			safe = false
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
