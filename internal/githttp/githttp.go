// Package githttp serves git's smart HTTP protocol for clone and fetch and
// the download half of the Git LFS API, and nothing else: the two upload-pack
// endpoints run `git upload-pack` on a mirror, the two LFS endpoints name and
// send the objects a repository references, every other service and every
// dumb-protocol path is refused with one fixed answer. There is no code here
// that could accept a push.
//
// The handler does not authenticate; the server wraps it in the clone
// credential check.
package githttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// DefaultMaxConcurrent bounds the git children serving clients at once.
	// Each fetch can use a core and a few hundred megabytes while it packs.
	DefaultMaxConcurrent = 16
	// DefaultMaxRequestBody caps an upload-pack request as sent (the wants
	// and haves of a negotiation round, usually gzip-compressed).
	DefaultMaxRequestBody = 16 << 20
	// maxInflateRatio bounds what a compressed request may expand to.
	maxInflateRatio = 8
	// advertiseTimeout bounds the ref advertisement.
	advertiseTimeout = 2 * time.Minute
	// uploadPackTimeout bounds one upload-pack RPC, pack transfer included.
	// It is long: a first clone of a large repository over a slow link.
	uploadPackTimeout = 6 * time.Hour
	// writeStallTimeout is how long one write to the client may block
	// before the transfer is abandoned.
	writeStallTimeout = 5 * time.Minute
	// maxAdvertisement caps the buffered ref advertisement.
	maxAdvertisement = 256 << 20
	// retryAfterSeconds is what a client over the concurrency limit is told.
	retryAfterSeconds = "5"

	// unsyncedRetryAfter is what a client asking for a repository whose
	// first sync has not completed is told: a first fetch takes a while.
	unsyncedRetryAfter = "60"
	// UnsyncedBody is the whole answer to a request for such a repository.
	UnsyncedBody = "this repository has not been mirrored yet: its first sync has not completed; try again later\n"
	// ForbiddenBody is the whole answer to anything but upload-pack.
	ForbiddenBody = "ghmirror is read-only: only clone and fetch (git-upload-pack over smart HTTP) are served\n"

	contentTypeAdvertisement = "application/x-git-upload-pack-advertisement"
	contentTypeRequest       = "application/x-git-upload-pack-request"
	contentTypeResult        = "application/x-git-upload-pack-result"
)

// uploadPackConfig repeats the serving half of the repository configuration
// for every child, so a mirror whose config file was damaged or predates a
// setting still hides the fetch staging refs.
var uploadPackConfig = []string{
	"uploadpack.hideRefs=refs/ghmirror/incoming",
	"uploadpack.allowReachableSHA1InWant=true",
	"uploadpack.allowFilter=true",
}

// Options configures a Handler. State, Mirror and Git are required.
type Options struct {
	// State resolves repository references; Mirror opens them by ID.
	State  *state.Store
	Mirror *mirror.Store
	// Git runs upload-pack.
	Git *gitx.Runner
	// LFS finds LFS objects; nil refuses the LFS endpoints. PublicURL is the
	// external base URL download links start with, required with it.
	LFS       *lfs.Reader
	PublicURL string
	// MaxConcurrent overrides DefaultMaxConcurrent.
	MaxConcurrent int
	// MaxRequestBody overrides DefaultMaxRequestBody.
	MaxRequestBody int64
	// TmpDir holds request bodies too large for memory while they are
	// received (<data>/.ghmirror/tmp); the system's when empty.
	TmpDir string
	// BodyStallTimeout and BodyTimeout override DefaultBodyStallTimeout
	// and DefaultBodyTimeout.
	BodyStallTimeout time.Duration
	BodyTimeout      time.Duration
	Logger           *slog.Logger
	Metrics          *obs.Metrics
}

// Handler serves the git endpoints Match recognises.
type Handler struct {
	state       *state.Store
	mirror      *mirror.Store
	git         *gitx.Runner
	sem         chan struct{}
	lfs         *lfs.Reader
	publicURL   string
	lfsSem      chan struct{}
	maxBody     int64
	tmpDir      string
	bodyStall   time.Duration
	bodyTimeout time.Duration
	log         *slog.Logger
	metrics     *obs.Metrics
}

// New validates the options and returns a Handler.
func New(opts Options) (*Handler, error) {
	if opts.State == nil || opts.Mirror == nil || opts.Git == nil {
		return nil, errors.New("githttp: State, Mirror and Git are required")
	}
	if opts.LFS != nil && opts.PublicURL == "" {
		return nil, errors.New("githttp: PublicURL is required with LFS")
	}
	h := &Handler{
		lfs: opts.LFS, publicURL: strings.TrimSuffix(opts.PublicURL, "/"), lfsSem: make(chan struct{}, maxLFSDownloads),
		state: opts.State, mirror: opts.Mirror, git: opts.Git,
		maxBody: opts.MaxRequestBody, log: opts.Logger, metrics: opts.Metrics,
		tmpDir: opts.TmpDir, bodyStall: opts.BodyStallTimeout, bodyTimeout: opts.BodyTimeout,
	}
	if h.bodyStall <= 0 {
		h.bodyStall = DefaultBodyStallTimeout
	}
	if h.bodyTimeout <= 0 {
		h.bodyTimeout = DefaultBodyTimeout
	}
	n := opts.MaxConcurrent
	if n <= 0 {
		n = DefaultMaxConcurrent
	}
	h.sem = make(chan struct{}, n)
	if h.maxBody <= 0 {
		h.maxBody = DefaultMaxRequestBody
	}
	if h.log == nil {
		h.log = obs.Discard()
	}
	if h.metrics == nil {
		h.metrics = obs.NewMetrics()
	}
	h.metrics.UploadPackSlots.Set(float64(n))
	return h, nil
}

// ServeHTTP answers one git request. Requests that are not git endpoints
// get 404; the server never routes those here.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := h.Match(r)
	noCache(w.Header())
	switch route.Kind {
	case KindForbidden:
		h.Forbidden(w)
	case KindInfoRefs:
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		h.serve(w, r, route, false, h.infoRefs)
	case KindUploadPack:
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		h.serve(w, r, route, true, h.uploadPack)
	case KindLFSBatch:
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		h.lfsBatch(w, r, route)
	case KindLFSObject:
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w, "GET, HEAD")
			return
		}
		h.lfsObject(w, r, route)
	default:
		http.NotFound(w, r)
	}
}

// Forbidden writes the fixed refusal. It reads nothing from the request and
// looks nothing up, so it is the same for every repository, existing or
// not, and safe to send before authentication.
func (h *Handler) Forbidden(w http.ResponseWriter) {
	h.metrics.UploadPack.WithLabelValues("forbidden").Inc()
	noCache(w.Header())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, ForbiddenBody)
}

// serve resolves the repository, receives the request body when there is
// one, and only then takes a concurrency slot and runs fn.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request, route Route, hasBody bool,
	fn func(http.ResponseWriter, *http.Request, *mirror.Repo, *spool) (int, error),
) {
	ctx := r.Context()
	repo, err := h.open(ctx, route.Repo)
	if errors.Is(err, errUnsynced) {
		// An empty repository would clone "successfully": say it is not
		// there yet instead, in a way git and CI retry loops understand.
		h.metrics.UploadPack.WithLabelValues("unsynced").Inc()
		w.Header().Set("Retry-After", unsyncedRetryAfter)
		http.Error(w, strings.TrimSuffix(UnsyncedBody, "\n"), http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		if errors.Is(err, state.ErrNotFound) || errors.Is(err, mirror.ErrNotExist) {
			http.Error(w, "repository not found", http.StatusNotFound)
			return
		}
		h.log.ErrorContext(ctx, "git request: resolve repository", "error", err.Error())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var body *spool
	if hasBody {
		var status int
		if body, status, err = h.prepare(w, r); err != nil {
			h.failed(w, r, repo, status, err)
			return
		}
		defer body.Close()
	}
	select {
	case h.sem <- struct{}{}:
	default:
		h.metrics.UploadPack.WithLabelValues("busy").Inc()
		w.Header().Set("Retry-After", retryAfterSeconds)
		http.Error(w, "too many concurrent git requests; retry shortly", http.StatusServiceUnavailable)
		return
	}
	h.metrics.UploadPackInFlight.Inc()
	defer func() {
		h.metrics.UploadPackInFlight.Dec()
		<-h.sem
	}()

	if status, err := fn(w, r, repo, body); err != nil {
		h.failed(w, r, repo, status, err)
		return
	}
	h.metrics.UploadPack.WithLabelValues("ok").Inc()
}

// failed counts and logs a request that did not complete and, when the
// response has not started (status is not 0), answers with the bare status
// text. What git or the system said goes to the log only: it can name
// paths and versions that are none of a client's business.
func (h *Handler) failed(w http.ResponseWriter, r *http.Request, repo *mirror.Repo, status int, err error) {
	ctx := r.Context()
	if ctx.Err() != nil {
		// The client went away; gitx has already killed the child.
		h.metrics.UploadPack.WithLabelValues("canceled").Inc()
		h.log.InfoContext(ctx, "git request canceled", "repo_id", repo.ID())
	} else {
		h.metrics.UploadPack.WithLabelValues("error").Inc()
		h.log.WarnContext(ctx, "git request failed", "repo_id", repo.ID(), "error", err.Error())
	}
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
	}
}

// errUnsynced: the repository is known and syncable, and no sync of it has
// completed yet.
var errUnsynced = errors.New("githttp: the repository has not been mirrored yet")

// open resolves a repository reference through the state DB and opens the
// mirror by its numeric ID. The reference is only ever a query parameter.
// A repository that is waiting for its first successful sync is
// errUnsynced, whether or not that sync has created the mirror already.
func (h *Handler) open(ctx context.Context, ref string) (*mirror.Repo, error) {
	row, err := h.state.Resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	awaited := row.LastSuccessAt.IsZero() && (row.Status == state.StatusPending || row.Status == state.StatusFailing)
	repo, err := h.mirror.Open(row.ID)
	if errors.Is(err, mirror.ErrNotExist) && awaited {
		return nil, errUnsynced
	}
	if err != nil {
		return nil, fmt.Errorf("githttp: open repository %d: %w", row.ID, err)
	}
	if awaited {
		mirrored, err := repo.Mirrored(ctx, row.LastSuccessAt)
		if err != nil {
			return nil, fmt.Errorf("githttp: repository %d: %w", row.ID, err)
		}
		if !mirrored {
			return nil, errUnsynced
		}
	}
	return repo, nil
}

// noCache sets the headers git's own HTTP backend sends on every response.
func noCache(h http.Header) {
	h.Set("Expires", "Fri, 01 Jan 1980 00:00:00 GMT")
	h.Set("Pragma", "no-cache")
	h.Set("Cache-Control", "no-cache, max-age=0, must-revalidate")
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}
