package web

import (
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// maxListed bounds the repository list page; the search narrows it.
	maxListed = 1000
	// maxQuery bounds the search text.
	maxQuery = 200
	// maxErrorShown bounds how much of a sync error a table cell shows.
	maxErrorShown = 300
)

type listRow struct {
	Name      string
	URL       string
	Status    state.Status
	Private   bool
	Archived  bool
	Fork      bool
	LastSync  timeView
	LastError string
	Size      string
	// StorageURL leads to what the size is made of.
	StorageURL string
	// NotMirrored marks a repository that awaits its first successful
	// sync, going by the state DB alone: the list starts no git.
	NotMirrored bool
}

type listView struct {
	Query     string
	Rows      []listRow
	Total     int
	Truncated bool
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) > maxQuery || !utf8.ValidString(query) {
		h.fail(w, r, http.StatusBadRequest, "Bad search", "The search text is too long or not valid text.")
		return
	}
	repos, err := h.state.ListRepos(r.Context(), state.ListFilter{Query: query})
	if err != nil {
		h.internal(w, r, "list repositories", err)
		return
	}
	view := listView{Query: query, Total: len(repos)}
	if len(repos) > maxListed {
		repos, view.Truncated = repos[:maxListed], true
	}
	view.Rows = h.listRows(repos)
	h.render(w, r, http.StatusOK, "list", page{Title: "Repositories", Data: view})
}

// listRows links each repository by name, or by name and ID when the name
// alone would lead to another repository that holds the same one.
func (h *Handler) listRows(repos []state.Repo) []listRow {
	holders := map[string]int{}
	for _, repo := range repos {
		holders[strings.ToLower(repo.FullName)]++
	}
	rows := make([]listRow, 0, len(repos))
	for _, repo := range repos {
		shadowed := holders[strings.ToLower(repo.FullName)] > 1
		l := newLinks(repo, shadowed)
		row := listRow{
			Name: repo.FullName, URL: l.Home(), Status: repo.Status,
			Private: repo.Private, Archived: repo.Archived, Fork: repo.Fork,
			LastSync: h.when(repo.LastSyncAt), LastError: truncate(repo.LastError, maxErrorShown),
			NotMirrored: repo.LastSuccessAt.IsZero() && (repo.Status == state.StatusPending || repo.Status == state.StatusFailing),
		}
		if repo.SizeBytes > 0 {
			row.Size = humanSize(repo.SizeBytes)
			if !row.NotMirrored { // its pages are there
				row.StorageURL = l.Storage()
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

type statusCount struct {
	Status state.Status
	Count  int
}

type statusView struct {
	// HasScheduler is false in a process that does not sync.
	HasScheduler bool
	LastCycle    timeView
	PausedReason string
	Counts       []statusCount
	Failing      []listRow
	LFS          *lfsView
}

func (h *Handler) statusPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var st SyncStatus
	view := statusView{HasScheduler: h.status != nil}
	if h.status != nil {
		var err error
		if st, err = h.status.SyncStatus(ctx); err != nil {
			h.internal(w, r, "read sync status", err)
			return
		}
		view.LastCycle, view.PausedReason = h.when(st.LastCycle), st.PausedReason
	} else {
		// No scheduler here: the state DB still knows what the writer did.
		var err error
		if st.Counts, err = h.state.CountByStatus(ctx); err != nil {
			h.internal(w, r, "count repositories", err)
			return
		}
		st.Failing, err = h.state.ListRepos(ctx, state.ListFilter{Statuses: []state.Status{state.StatusFailing}})
		if err != nil {
			h.internal(w, r, "list failing repositories", err)
			return
		}
	}
	for status, n := range st.Counts {
		view.Counts = append(view.Counts, statusCount{Status: status, Count: n})
	}
	sort.Slice(view.Counts, func(i, j int) bool { return view.Counts[i].Status < view.Counts[j].Status })
	if len(st.Failing) > maxListed {
		st.Failing = st.Failing[:maxListed]
	}
	view.Failing = h.listRows(st.Failing)
	objects, err := h.state.LFSTotals(ctx)
	if err != nil {
		h.internal(w, r, "count LFS objects", err)
		return
	}
	view.LFS = h.lfsView(objects)
	h.render(w, r, http.StatusOK, "status", page{Title: "Sync status", Data: view})
}
