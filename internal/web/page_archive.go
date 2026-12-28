package web

import (
	"errors"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/justin13888/ghmirror/internal/state"
)

// archivePage is a kind of what is archived, as the pages name it.
type archivePage struct {
	Kind state.ArchiveKind
	// Keyword is the route's, and the name of the tab.
	Keyword string
	Title   string
	// States are those a listing can be narrowed to.
	States []string
}

var archivePages = map[Kind]archivePage{
	KindIssues:   {state.ArchiveIssue, "issues", "Issues", []string{"open", "closed"}},
	KindPulls:    {state.ArchivePull, "pulls", "Pull requests", []string{"open", "merged", "closed"}},
	KindReleases: {state.ArchiveRelease, "releases", "Releases", nil},
}

const maxArchivePage = 100000

// archiveOf returns how the last read of a kind went, nil when there was none:
// then the repository has no such pages.
func (rc *repoCtx) archiveOf(kind state.ArchiveKind) *state.ArchiveSync {
	for i := range rc.archived {
		if rc.archived[i].Kind == kind {
			return &rc.archived[i]
		}
	}
	return nil
}

type filterLink struct {
	Name, URL string
	Active    bool
}

type archiveRow struct {
	Title, URL, State, Author string
	// Number is empty for a release.
	Number   string
	Created  timeView
	Updated  timeView
	Comments int
	Deleted  bool
}

type archiveListView struct {
	Page      archivePage
	SyncedAt  timeView
	LastError string
	Filters   []filterLink
	Rows      []archiveRow
	Pager     pagerView
}

func (h *Handler) archiveList(w http.ResponseWriter, r *http.Request, rc *repoCtx, p archivePage) {
	sync := rc.archiveOf(p.Kind)
	if sync == nil {
		h.notFound(w, r)
		return
	}
	base := rc.links.Archive(p.Keyword)
	v := archiveListView{Page: p, SyncedAt: h.when(sync.SyncedAt), LastError: truncate(sync.LastError, maxErrorShown)}
	only := r.URL.Query().Get("state")
	if !slices.Contains(p.States, only) {
		only = ""
	}
	at := base
	if len(p.States) > 0 {
		v.Filters = append(v.Filters, filterLink{"all", base, only == ""})
	}
	for _, s := range p.States {
		u := base + "?state=" + url.QueryEscape(s)
		if v.Filters = append(v.Filters, filterLink{s, u, only == s}); only == s {
			at = u
		}
	}
	n := pageParam(r, maxArchivePage)
	items, err := h.state.ArchiveItems(r.Context(), rc.row.ID, p.Kind, only, (n-1)*storageRows, storageRows+1)
	if err != nil {
		h.internal(w, r, "list the archive", err)
		return
	}
	items, v.Pager = pageOf(items, at, n)
	for _, i := range items {
		row := archiveRow{
			Title: i.Title, URL: rc.links.Archived(p.Keyword, i.Number), State: i.State, Author: i.Author,
			Created: h.when(i.CreatedAt), Updated: h.when(i.ActivityAt), Comments: i.Comments + i.ReviewComments, Deleted: !i.DeletedAt.IsZero(),
		}
		if p.Kind != state.ArchiveRelease {
			row.Number = strconv.FormatInt(i.Number, 10)
		}
		v.Rows = append(v.Rows, row)
	}
	h.render(w, r, http.StatusOK, "archive", page{Title: p.Title + " · " + rc.row.FullName, Repo: rc.head(), Tab: p.Keyword, Data: v})
}

type versionLink struct {
	URL    string
	Taken  timeView
	Active bool
}

// archivedHead is what the pages of a thread and of a release have in common.
type archivedHead struct {
	Page      archivePage
	ListURL   string
	Upstream  string
	Fetched   timeView
	DeletedAt timeView
	// Superseded: this is not the version upstream has now.
	Superseded bool
	Versions   []versionLink
}

// archiveID reads a number out of a path, zero when it is none.
func archiveID(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 || strconv.FormatInt(n, 10) != s {
		return 0
	}
	return n
}

func (h *Handler) archiveItem(w http.ResponseWriter, r *http.Request, rc *repoCtx, p archivePage, rest string) {
	ctx, number := r.Context(), archiveID(rest)
	if rc.archiveOf(p.Kind) == nil || number == 0 {
		h.notFound(w, r)
		return
	}
	item, err := h.state.ArchiveItem(ctx, rc.row.ID, p.Kind, number)
	if errors.Is(err, state.ErrNotFound) {
		h.notFound(w, r)
		return
	}
	if err != nil {
		h.internal(w, r, "read the archive", err)
		return
	}
	versions, err := h.state.ArchiveVersions(ctx, rc.row.ID, p.Kind, number)
	if err != nil {
		h.internal(w, r, "read the archive", err)
		return
	}
	self, shown := rc.links.Archived(p.Keyword, number), item.Version
	if q := r.URL.Query().Get("version"); q != "" {
		shown = int(min(archiveID(q), int64(item.Version)+1))
	}
	head := archivedHead{Page: p, ListURL: rc.links.Archive(p.Keyword), DeletedAt: h.when(item.DeletedAt), Superseded: shown != item.Version}
	found := false
	for _, v := range versions {
		link := versionLink{URL: self, Taken: h.when(v.TakenAt), Active: v.Version == shown}
		if v.Version != item.Version {
			link.URL += "?version=" + strconv.Itoa(v.Version)
		}
		found = found || link.Active
		head.Versions = append(head.Versions, link)
	}
	if !found {
		h.fail(w, r, http.StatusNotFound, "Not found", "There is no such version, or not any more.")
		return
	}
	doc, err := h.archive.Read(rc.row.ID, p.Kind, number, shown)
	if errors.Is(err, fs.ErrNotExist) {
		// Retention removes the file first.
		h.fail(w, r, http.StatusNotFound, "Not found", "There is no such version, or not any more.")
		return
	}
	if err != nil {
		h.internal(w, r, "read the archive", err)
		return
	}
	head.Fetched = h.when(doc.FetchedAt)
	if doc.Release != nil {
		h.release(w, r, rc, head, doc.Release)
		return
	}
	if head.Superseded {
		self += "?version=" + strconv.Itoa(shown)
	}
	h.thread(w, r, rc, head, doc.Thread, self)
}

// asset sends a file of a release. Unlike a file of the repository it is
// always a download.
func (h *Handler) asset(w http.ResponseWriter, r *http.Request, rc *repoCtx, rest string) {
	id := archiveID(rest)
	if rc.archiveOf(state.ArchiveRelease) == nil || id == 0 {
		h.notFound(w, r)
		return
	}
	assets, err := h.state.ArchiveAssets(r.Context(), rc.row.ID)
	if err != nil {
		h.internal(w, r, "read the archive", err)
		return
	}
	asset, ok := assets[id]
	if !ok || asset.StoredAt.IsZero() {
		h.notFound(w, r)
		return
	}
	f, err := h.archive.OpenAsset(rc.row.ID, id)
	if errors.Is(err, fs.ErrNotExist) {
		h.notFound(w, r)
		return
	}
	if err != nil {
		h.internal(w, r, "open an asset", err)
		return
	}
	defer func() { _ = f.Close() }()
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": asset.Name})
	if disposition == "" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", disposition)
	http.ServeContent(&patientWriter{w}, r, "", asset.StoredAt, f)
}

// patientWriter lets a download take as long as it needs while the client
// keeps reading.
type patientWriter struct{ http.ResponseWriter }

func (w *patientWriter) Write(p []byte) (int, error) {
	stallDeadline(w.ResponseWriter)
	return w.ResponseWriter.Write(p)
}
