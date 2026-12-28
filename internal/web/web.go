// Package web is the server-rendered HTML browser of the mirrors: the
// repository list, the sync status, the storage used, and each repository's files, history,
// refs and snapshot timeline (docs/spec.md section 7). It only reads.
//
// The handler does not authenticate; the server wraps it in the session
// check. Repositories are found through the state DB by the name in the
// URL and opened by numeric ID; no part of a request becomes a path.
package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
)

// ContentSecurityPolicy is sent with every response: nothing but our own
// stylesheet and images loads, nothing scripts, nothing frames us.
const ContentSecurityPolicy = "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'"

const (
	// maxConcurrentBundles is how many bundle downloads are assembled at
	// once; further requests are asked to come back.
	maxConcurrentBundles = 4
	// maxConcurrentPages is how many repository pages are built at once.
	// Each runs a handful of short git children (and a commit page a diff
	// of up to ten seconds), so this bounds the git processes the browser
	// can cause, whoever asks and however often.
	maxConcurrentPages = 16
	// maxConcurrentDownloads is how many raw files stream at once. They
	// are counted apart from pages: a slow download must not keep people
	// from browsing.
	maxConcurrentDownloads = 8
	// pageSlotWait is how long a request waits for a slot before it is
	// asked to come back.
	pageSlotWait = 3 * time.Second
	// busyRetryAfter is the Retry-After of that answer, in seconds.
	busyRetryAfter = "5"
)

// SetSecurityHeaders puts the headers every response on the public port
// carries.
func SetSecurityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", ContentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
}

// Viewer is the signed-in user as the page header shows them.
type Viewer struct {
	// Name is the display name.
	Name string
	// LogoutToken is the CSRF token of the sign-out form.
	LogoutToken string
}

// SyncStatus is what the scheduler reports on the status page.
type SyncStatus struct {
	// LastCycle is when the last discovery cycle completed; zero if none
	// has yet.
	LastCycle time.Time
	// PausedReason is why syncing is paused (rate limit, disk guard); ""
	// when it is running.
	PausedReason string
	// Counts is the number of repositories in each status.
	Counts map[state.Status]int
	// Failing lists the repositories whose last sync failed.
	Failing []state.Repo
}

// StatusSource feeds the status page. The scheduler implements it.
type StatusSource interface {
	SyncStatus(ctx context.Context) (SyncStatus, error)
}

// Options configures a Handler. PublicURL, State and Mirror are required.
type Options struct {
	// PublicURL is the external base URL, for clone URLs.
	PublicURL string
	State     *state.Store
	Mirror    *mirror.Store
	// Status feeds /-/status. Nil in a process that does not sync (a
	// read-only replica): the page then shows the state DB's counts only.
	Status StatusSource
	// LFS says that LFS objects are mirrored; the pages mention them only
	// then.
	LFS bool
	// Archive holds what is archived of issues, pull requests and releases;
	// nil shows none.
	Archive *archive.Dir
	// Viewer returns the signed-in user of a request, if any.
	Viewer func(*http.Request) (Viewer, bool)
	// RenderBudget is how long a page waits for a README to be rendered
	// or a file to be highlighted before it shows the content plain. Zero
	// is the default of 2 seconds; negative waits as long as the request
	// lasts.
	RenderBudget time.Duration
	Clock        clock.Clock
	Logger       *slog.Logger
	Metrics      *obs.Metrics
}

// Handler serves the HTML routes.
type Handler struct {
	publicURL string
	state     *state.Store
	mirror    *mirror.Store
	status    StatusSource
	lfs       bool
	archive   *archive.Dir
	viewer    func(*http.Request) (Viewer, bool)
	clock     clock.Clock
	log       *slog.Logger
	pages     pageSet
	// bundles bounds concurrent bundle downloads: each packs a whole
	// repository.
	bundles chan struct{}
	// pages and downloads bound the requests that run git children.
	pageSlots chan struct{}
	downloads chan struct{}
	pageWait  time.Duration
	renders   *renderPool
	// highlight tokenises and prints one file until told to stop; format,
	// except in a test that needs a highlighter slower than its budget.
	highlight highlighter
	metrics   *obs.Metrics
}

// New validates the options and parses the embedded templates.
func New(opts Options) (*Handler, error) {
	if opts.PublicURL == "" || opts.State == nil || opts.Mirror == nil {
		return nil, errors.New("web: PublicURL, State and Mirror are required")
	}
	pages, err := loadPages()
	if err != nil {
		return nil, err
	}
	h := &Handler{
		publicURL: strings.TrimSuffix(opts.PublicURL, "/"),
		state:     opts.State, mirror: opts.Mirror, status: opts.Status, lfs: opts.LFS, archive: opts.Archive, viewer: opts.Viewer,
		clock: opts.Clock, log: opts.Logger, pages: pages,
		bundles:   make(chan struct{}, maxConcurrentBundles),
		pageSlots: make(chan struct{}, maxConcurrentPages), downloads: make(chan struct{}, maxConcurrentDownloads),
		pageWait: pageSlotWait, highlight: format, metrics: opts.Metrics,
	}
	if h.metrics == nil {
		h.metrics = obs.NewMetrics()
	}
	budget := opts.RenderBudget
	if budget == 0 {
		budget = defaultRenderBudget
	}
	h.renders = newRenderPool(budget, func(kind string) { h.metrics.RenderFallbacks.WithLabelValues(kind).Inc() })
	if h.clock == nil {
		h.clock = clock.System{}
	}
	if h.log == nil {
		h.log = obs.Discard()
	}
	if h.viewer == nil {
		h.viewer = func(*http.Request) (Viewer, bool) { return Viewer{}, false }
	}
	return h, nil
}

// ServeHTTP renders one page. Every route is read-only: anything but GET
// and HEAD is refused before the path is looked at.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	SetSecurityHeaders(w.Header())
	// Pages show private source: nothing is to be kept by shared caches or
	// left in the browser's.
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		h.fail(w, r, http.StatusMethodNotAllowed, "Method not allowed", "This interface is read-only.")
		return
	}
	route := Parse(r.URL.Path)
	switch route.Kind {
	case KindList:
		h.list(w, r)
	case KindStatus:
		h.statusPage(w, r)
	case KindStorage:
		h.storage(w, r)
	case KindStorageOrg:
		h.storageOrg(w, r, route.Org)
	case KindNotFound:
		h.notFound(w, r)
	default:
		h.repoRoute(w, r, route)
	}
}

// repoRoute resolves the repository and dispatches to its page.
func (h *Handler) repoRoute(w http.ResponseWriter, r *http.Request, route Route) {
	if bare, ok := strings.CutSuffix(route.Repo, ".git"); ok && route.Kind == KindRepo {
		// Someone opened the clone URL in a browser.
		if rc, found := h.load(w, r, bare, false); found {
			http.Redirect(w, r, rc.links.Home(), http.StatusFound)
		}
		return
	}
	rc, ok := h.load(w, r, route.Repo, true)
	if !ok {
		return
	}
	if route.Kind == KindRepo {
		if rc.repo != nil {
			if !h.acquire(w, r, h.pageSlots) {
				return
			}
			defer func() { <-h.pageSlots }()
		}
		h.summary(w, r, rc)
		return
	}
	if rc.repo == nil {
		h.noData(w, r, rc, http.StatusNotFound)
		return
	}
	// Bundles have their own, smaller, bound.
	if route.Kind != KindBundle {
		slots := h.pageSlots
		if route.Kind == KindRaw || route.Kind == KindAsset {
			slots = h.downloads
		}
		if !h.acquire(w, r, slots) {
			return
		}
		defer func() { <-slots }()
	}
	switch route.Kind {
	case KindTree:
		h.tree(w, r, rc, route.Rest)
	case KindBlob:
		h.blob(w, r, rc, route.Rest)
	case KindRaw:
		h.raw(w, r, rc, route.Rest)
	case KindCommits:
		h.commits(w, r, rc, route.Rest)
	case KindCommit:
		h.commit(w, r, rc, route.Rest)
	case KindRefs:
		h.refs(w, r, rc)
	case KindHistory:
		h.history(w, r, rc)
	case KindSnapshot:
		h.snapshot(w, r, rc, route.Rest)
	case KindBundle:
		h.bundle(w, r, rc)
	case KindStorageRepo:
		h.storageRepo(w, r, rc)
	case KindIssues, KindPulls, KindReleases:
		h.archiveList(w, r, rc, archivePages[route.Kind])
	case KindIssue, KindPull, KindRelease:
		h.archiveItem(w, r, rc, archivePages[route.Kind-1], route.Rest)
	case KindAsset:
		h.asset(w, r, rc, route.Rest)
	default:
		h.notFound(w, r)
	}
}

// acquire takes a slot, waiting briefly when all are in use. When it
// reports false the request has been answered: 503 with Retry-After, or
// nothing if the client is gone.
func (h *Handler) acquire(w http.ResponseWriter, r *http.Request, slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	timer := time.NewTimer(h.pageWait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return true
	case <-r.Context().Done():
		return false
	case <-timer.C:
	}
	w.Header().Set("Retry-After", busyRetryAfter)
	h.fail(w, r, http.StatusServiceUnavailable, "Busy", "The mirror is busy with other requests. Try again in a moment.")
	return false
}

// repoCtx is a resolved repository: its state row, its mirror when a sync
// has put data on disk, and the links of its pages.
type repoCtx struct {
	row   state.Repo
	repo  *mirror.Repo
	links links
	// archived is how the reads of issues, pull requests and releases went;
	// a kind that was never read is not in it.
	archived []state.ArchiveSync
}

// load resolves a repository reference. When it reports false the response
// has been written.
func (h *Handler) load(w http.ResponseWriter, r *http.Request, ref string, render bool) (*repoCtx, bool) {
	row, err := h.state.Resolve(r.Context(), ref)
	if err != nil {
		if errors.Is(err, state.ErrNotFound) {
			h.fail(w, r, http.StatusNotFound, "Repository not found",
				"No mirrored repository has that name. It may never have been mirrored, or its data has expired.")
			return nil, false
		}
		h.internal(w, r, "resolve repository", err)
		return nil, false
	}
	rc := &repoCtx{row: row, links: newLinks(row, strings.Contains(ref, "~"))}
	if !render {
		return rc, true
	}
	repo, err := h.mirror.Open(row.ID)
	switch {
	case errors.Is(err, mirror.ErrNotExist):
		return rc, true
	case err != nil:
		h.internal(w, r, "open repository", err)
		return nil, false
	}
	// The directory of a first sync that has not succeeded is not a
	// mirror yet: it would browse, and clone, as an empty repository.
	mirrored, err := repo.Mirrored(r.Context(), row.LastSuccessAt)
	if err != nil {
		h.gitErr(w, r, "look for the snapshot log", err)
		return nil, false
	}
	if mirrored {
		rc.repo = repo
	}
	if h.archive != nil {
		if rc.archived, err = h.state.ArchiveSyncs(r.Context(), row.ID); err != nil {
			h.internal(w, r, "read the state of the archive", err)
			return nil, false
		}
	}
	return rc, true
}
