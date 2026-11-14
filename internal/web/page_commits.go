package web

import (
	"net/http"

	"github.com/justin13888/ghmirror/internal/mirror"
)

const (
	// commitsPerPage is the length of one page of the commit log.
	commitsPerPage = 50
	// maxCommitPage bounds ?page= so the skip handed to git stays small
	// enough to be answered quickly.
	maxCommitPage = 2000
	// maxDiffShown caps the patch on a commit page.
	maxDiffShown = 512 << 10
)

type commitRow struct {
	SHA     string
	URL     string
	Subject string
	Author  string
	When    timeView
}

func (h *Handler) commitRow(l links, c mirror.Commit) commitRow {
	return commitRow{SHA: c.OID, URL: l.Commit(c.OID), Subject: c.Subject, Author: c.AuthorName, When: h.when(c.AuthorTime)}
}

type commitsView struct {
	Rev     string
	Rows    []commitRow
	Page    int
	PrevURL string
	NextURL string
	TreeURL string
}

func (h *Handler) commits(w http.ResponseWriter, r *http.Request, rc *repoCtx, rest string) {
	ctx := r.Context()
	rev, p, err := rc.repo.ResolveRev(ctx, rest)
	if err == nil && p != "" {
		err = mirror.ErrNotFound // the log is of a revision, not of a path
	}
	if err != nil {
		h.gitErr(w, r, "resolve revision", err)
		return
	}
	n := pageParam(r, maxCommitPage)
	// One more than a page, to know whether there is a next one.
	log, err := rc.repo.Log(ctx, rev.OID, (n-1)*commitsPerPage, commitsPerPage+1)
	if err != nil {
		h.gitErr(w, r, "read log", err)
		return
	}
	base := rc.links.Commits(rev.Name)
	view := commitsView{Rev: rev.Name, Page: n, TreeURL: rc.links.Tree(rev.Name, "")}
	if n > 1 {
		view.PrevURL = paged(base, n-1)
	}
	if len(log) > commitsPerPage {
		log = log[:commitsPerPage]
		if n < maxCommitPage {
			view.NextURL = paged(base, n+1)
		}
	}
	for _, c := range log {
		view.Rows = append(view.Rows, h.commitRow(rc.links, c))
	}
	h.render(w, r, http.StatusOK, "commits", page{
		Title: "Commits · " + rc.row.FullName, Repo: rc.head(), Tab: "commits", Data: view,
	})
}

type parentLink struct {
	SHA string
	URL string
}

type commitView struct {
	SHA       string
	Subject   string
	Body      string
	Author    string
	Email     string
	When      timeView
	Committer string
	Committed timeView
	Parents   []parentLink
	TreeURL   string
	Files     []diffFile
	Truncated bool
}

func (h *Handler) commit(w http.ResponseWriter, r *http.Request, rc *repoCtx, sha string) {
	ctx := r.Context()
	c, err := rc.repo.Commit(ctx, sha)
	if err != nil {
		h.gitErr(w, r, "read commit", err)
		return
	}
	diff, err := rc.repo.Diff(ctx, c.OID, maxDiffShown, 0)
	if err != nil {
		h.gitErr(w, r, "read diff", err)
		return
	}
	view := commitView{
		SHA: c.OID, Subject: c.Subject, Body: c.Body,
		Author: c.AuthorName, Email: c.AuthorEmail, When: h.when(c.AuthorTime),
		TreeURL: rc.links.Tree(c.OID, ""), Files: parseDiff(diff.Patch), Truncated: diff.Truncated,
	}
	if c.CommitterName != c.AuthorName || !c.CommitTime.Equal(c.AuthorTime) {
		view.Committer, view.Committed = c.CommitterName, h.when(c.CommitTime)
	}
	for _, parent := range c.Parents {
		view.Parents = append(view.Parents, parentLink{SHA: parent, URL: rc.links.Commit(parent)})
	}
	h.render(w, r, http.StatusOK, "commit", page{
		Title: c.Subject + " · " + rc.row.FullName, Repo: rc.head(), Tab: "commits", Data: view,
	})
}
