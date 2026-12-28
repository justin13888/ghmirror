package web

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"time"

	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
)

//go:embed templates/*.html
var templateFS embed.FS

// pageNames are the page templates; each is parsed with the layout.
var pageNames = []string{
	"list", "status", "summary", "tree", "blob", "commits", "commit", "refs", "history", "snapshot", "message",
	"storage", "storage_org", "storage_repo", "archive", "thread", "release",
}

type pageSet map[string]*template.Template

func loadPages() (pageSet, error) {
	funcs := template.FuncMap{"short": shortSHA}
	set := pageSet{}
	for _, name := range pageNames {
		t, err := template.New(name).Funcs(funcs).ParseFS(templateFS,
			"templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("web: parse template %s: %w", name, err)
		}
		set[name] = t
	}
	return set, nil
}

// page is what the layout renders around a page's own data.
type page struct {
	Title  string
	Viewer *Viewer
	// Repo is set on repository pages: the heading and the tabs.
	Repo *repoHead
	// Tab is the active tab: code, commits, refs, history, storage, or the
	// kind of what is archived.
	Tab  string
	Data any
}

// repoHead is the heading shared by a repository's pages.
type repoHead struct {
	Name     string
	Links    links
	Status   state.Status
	Private  bool
	Archived bool
	Fork     bool
	// HasData is false when nothing is on disk: the tabs lead nowhere.
	HasData bool
	// Archive are the tabs of what is archived.
	Archive []archivePage
}

func (rc *repoCtx) head() *repoHead {
	head := &repoHead{
		Name: rc.row.FullName, Links: rc.links, Status: rc.row.Status,
		Private: rc.row.Private, Archived: rc.row.Archived, Fork: rc.row.Fork, HasData: rc.repo != nil,
	}
	for _, kind := range []Kind{KindIssues, KindPulls, KindReleases} {
		if p := archivePages[kind]; rc.archiveOf(p.Kind) != nil {
			head.Archive = append(head.Archive, p)
		}
	}
	return head
}

// render executes a page into memory first, so a template failure is a
// clean 500 and never half a page.
func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, name string, p page) {
	if v, ok := h.viewer(r); ok {
		p.Viewer = &v
	}
	var buf bytes.Buffer
	if err := h.pages[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		h.log.ErrorContext(r.Context(), "render page", "page", name, "error", err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// message is the body of an error or notice page.
type message struct {
	Heading string
	Detail  string
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, status int, heading, detail string) {
	h.render(w, r, status, "message", page{Title: heading, Data: message{Heading: heading, Detail: detail}})
}

func (h *Handler) notFound(w http.ResponseWriter, r *http.Request) {
	h.fail(w, r, http.StatusNotFound, "Not found", "There is no such page.")
}

// internal logs the cause and shows none of it.
func (h *Handler) internal(w http.ResponseWriter, r *http.Request, what string, err error) {
	if r.Context().Err() != nil {
		return // the client went away; there is nobody to answer
	}
	h.log.ErrorContext(r.Context(), "web: "+what, "error", err.Error())
	h.fail(w, r, http.StatusInternalServerError, "Something went wrong", "The error has been logged.")
}

// gitErr answers a failed repository read.
func (h *Handler) gitErr(w http.ResponseWriter, r *http.Request, what string, err error) {
	switch {
	case errors.Is(err, mirror.ErrNotFound), errors.Is(err, mirror.ErrInvalid):
		h.fail(w, r, http.StatusNotFound, "Not found", "This repository has no such revision or path.")
	case errors.Is(err, mirror.ErrEmptyRepo):
		h.fail(w, r, http.StatusNotFound, "Empty repository", "This repository has no commits.")
	case errors.Is(err, mirror.ErrTooLarge):
		h.fail(w, r, http.StatusUnprocessableEntity, "Too large to display",
			"This is larger than the browser shows. Clone the repository to read it.")
	default:
		h.internal(w, r, what, err)
	}
}

// noData explains a repository that is known but has nothing to show:
// nothing on disk, or only what a first sync that has not succeeded left.
func (h *Handler) noData(w http.ResponseWriter, r *http.Request, rc *repoCtx, status int) {
	heading, detail := "Nothing to browse", "There is no data for this repository on disk."
	switch rc.row.Status {
	case state.StatusPending:
		heading, detail = notMirroredYet, "This repository is known but has not been mirrored yet. It can be browsed and cloned after its first sync."
	case state.StatusFailing:
		heading, detail = notMirroredYet, "The first sync of this repository has not succeeded yet. It can be browsed and cloned once one has."
		if rc.row.LastError != "" {
			detail += " Last sync error: " + truncate(rc.row.LastError, maxErrorShown)
		}
	case state.StatusSkipped:
		detail = "This repository is excluded by the mirror's filters and was never cloned."
	case state.StatusExpired:
		detail = "This repository left the mirror and its data was removed after the retention window."
	}
	h.render(w, r, status, "message", page{
		Title: rc.row.FullName, Repo: rc.head(),
		Data: message{Heading: heading, Detail: detail},
	})
}

// notMirroredYet heads the page of a repository that awaits its first
// successful sync.
const notMirroredYet = "Not mirrored yet"

// timeView is a moment as the pages show it.
type timeView struct {
	// ISO is the machine-readable form; "" for the zero time.
	ISO string
	// Abs is the full UTC time, Rel how long ago it was.
	Abs string
	Rel string
}

func (h *Handler) when(t time.Time) timeView {
	if t.IsZero() {
		return timeView{}
	}
	t = t.UTC()
	abs := t.Format("2006-01-02 15:04:05 UTC")
	return timeView{ISO: t.Format(time.RFC3339), Abs: abs, Rel: relTime(h.clock.Now().Sub(t), abs)}
}

func relTime(d time.Duration, abs string) string {
	switch {
	case d < 0 || d > 365*24*time.Hour:
		return abs
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func shortSHA(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

// pageParam reads ?page=N, 1-based, clamped to a range a handler can turn
// into a bounded skip.
func pageParam(r *http.Request, maxPage int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || n < 1 {
		return 1
	}
	return min(n, maxPage)
}
