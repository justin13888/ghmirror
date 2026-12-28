package githttp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// maxLFSDownloads bounds the objects sent to clients at once. They start
	// no git child; git-lfs asks for eight at a time.
	maxLFSDownloads = 64
	// maxLFSBatch and maxLFSBatchBody bound one batch request. git-lfs puts
	// 100 objects in one.
	maxLFSBatch     = 1000
	maxLFSBatchBody = 1 << 20

	lfsBatchEndpoint  = "info/lfs/objects/batch"
	lfsObjectEndpoint = "info/lfs/objects/"

	opBatch    = "batch"
	opDownload = "download"
)

// lfsForbiddenMessage is what a client that wants to upload is told.
const lfsForbiddenMessage = "ghmirror is read-only: LFS objects can only be downloaded"

// Match is the package's Match, except that the LFS endpoints are refused
// like any other service when LFS is off.
func (h *Handler) Match(r *http.Request) Route {
	route := Match(r)
	if h.lfs == nil && (route.Kind == KindLFSBatch || route.Kind == KindLFSObject) {
		return Route{Kind: KindForbidden, Repo: route.Repo}
	}
	return route
}

// lfsError answers with the error document of the LFS API.
func lfsError(w http.ResponseWriter, status int, message string) {
	writeLFS(w, status, map[string]string{"message": message})
}

func writeLFS(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", lfs.MediaType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// lfsRepo resolves the repository of an LFS request; without one it has
// answered.
func (h *Handler) lfsRepo(w http.ResponseWriter, r *http.Request, op string, route Route) *mirror.Repo {
	repo, err := h.open(r.Context(), route.Repo)
	switch {
	case err == nil:
		return repo
	case errors.Is(err, errUnsynced):
		h.countLFS(op, "unsynced")
		w.Header().Set("Retry-After", unsyncedRetryAfter)
		lfsError(w, http.StatusServiceUnavailable, strings.TrimSuffix(UnsyncedBody, "\n"))
	case errors.Is(err, state.ErrNotFound), errors.Is(err, mirror.ErrNotExist):
		h.countLFS(op, "not_found")
		lfsError(w, http.StatusNotFound, "repository not found")
	default:
		h.lfsFailed(w, r, op, "resolve repository", err)
	}
	return nil
}

func (h *Handler) countLFS(op, outcome string) {
	h.metrics.LFSRequests.WithLabelValues(op, outcome).Inc()
}

// lfsFailed logs a failure of ours and answers without its details.
func (h *Handler) lfsFailed(w http.ResponseWriter, r *http.Request, op, what string, err error) {
	h.countLFS(op, "error")
	h.log.ErrorContext(r.Context(), "lfs request: "+what, "error", err.Error())
	lfsError(w, http.StatusInternalServerError, "internal error")
}

// lfsBatch answers the batch API: for each object, where to download it or
// why it cannot be. An object the repository does not reference and one that
// is not mirrored get an error of their own; the others are not affected.
func (h *Handler) lfsBatch(w http.ResponseWriter, r *http.Request, route Route) {
	refuse := func(status int, message string) {
		h.countLFS(opBatch, "refused")
		lfsError(w, status, message)
	}
	repo := h.lfsRepo(w, r, opBatch, route)
	if repo == nil {
		return
	}
	body, err := h.receive(w, r, maxLFSBatchBody)
	switch {
	case errors.Is(err, errBodyTooLarge):
		refuse(http.StatusRequestEntityTooLarge, "the request is too large; ask for fewer objects")
		return
	case errors.Is(err, errBodyTimeout):
		refuse(http.StatusRequestTimeout, "timed out receiving the request")
		return
	case err != nil:
		refuse(http.StatusBadRequest, "the request could not be read")
		return
	}
	defer body.Close()
	var in lfs.BatchRequest
	content, err := body.Reader()
	if err != nil {
		h.lfsFailed(w, r, opBatch, "read request", err)
		return
	}
	if err := json.NewDecoder(content).Decode(&in); err != nil {
		refuse(http.StatusUnprocessableEntity, "the request is not a batch request")
		return
	}
	switch {
	case in.Operation != opDownload:
		refuse(http.StatusForbidden, lfsForbiddenMessage)
		return
	case in.HashAlgo != "" && in.HashAlgo != "sha256":
		refuse(http.StatusConflict, "only sha256 object IDs are supported")
		return
	case len(in.Objects) > maxLFSBatch:
		refuse(http.StatusRequestEntityTooLarge, "too many objects in one request")
		return
	}
	out := lfs.BatchResponse{Transfer: "basic", HashAlgo: "sha256", Objects: make([]lfs.BatchObject, 0, len(in.Objects))}
	for _, o := range in.Objects {
		answer := lfs.BatchObject{OID: o.OID, Size: o.Size}
		size, err := h.lfs.Find(r.Context(), repo.ID(), o.OID)
		switch {
		case err == nil:
			// No header: git-lfs sends the credential it has for this host.
			answer.Size = size
			answer.Actions = map[string]lfs.Action{opDownload: {
				Href: h.publicURL + "/" + route.Repo + gitSuffix + "/" + lfsObjectEndpoint + o.OID,
			}}
		case lfsMissing(err) != "":
			answer.Error = &lfs.ObjectError{Code: http.StatusNotFound, Message: lfsMissing(err)}
		default:
			h.lfsFailed(w, r, opBatch, "find object", err)
			return
		}
		out.Objects = append(out.Objects, answer)
	}
	h.countLFS(opBatch, "ok")
	writeLFS(w, http.StatusOK, out)
}

// lfsMissing is what to tell a client about an object it cannot have; ""
// when err is something else.
func lfsMissing(err error) string {
	switch {
	case errors.Is(err, lfs.ErrNotFound):
		return "this repository references no such object"
	case errors.Is(err, lfs.ErrNotStored):
		return "this object is not mirrored; the repository's page says why"
	}
	return ""
}

// lfsObject sends one object. Range requests work, so an interrupted
// download can be resumed.
func (h *Handler) lfsObject(w http.ResponseWriter, r *http.Request, route Route) {
	repo := h.lfsRepo(w, r, opDownload, route)
	if repo == nil {
		return
	}
	select {
	case h.lfsSem <- struct{}{}:
		defer func() { <-h.lfsSem }()
	default:
		h.countLFS(opDownload, "busy")
		w.Header().Set("Retry-After", retryAfterSeconds)
		lfsError(w, http.StatusServiceUnavailable, "too many concurrent downloads; retry shortly")
		return
	}
	object, err := h.lfs.Open(r.Context(), repo.ID(), route.OID)
	if message := lfsMissing(err); message != "" {
		h.countLFS(opDownload, "not_found")
		lfsError(w, http.StatusNotFound, message)
		return
	}
	if err != nil {
		h.lfsFailed(w, r, opDownload, "open object", err)
		return
	}
	defer func() { _ = object.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+route.OID+`"`)
	out := &objectWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
	source := &watchedReader{ReadSeeker: object}
	http.ServeContent(out, r, "", time.Time{}, source)
	switch {
	case source.err != nil:
		h.countLFS(opDownload, "error")
		h.log.ErrorContext(r.Context(), "lfs request: read object", "repo_id", repo.ID(), "error", source.err.Error())
	case out.err != nil:
		h.countLFS(opDownload, "canceled")
	default:
		h.countLFS(opDownload, "ok")
	}
}

// objectWriter renews the write deadline before every write, so a client
// that stops reading does not hold a slot, and remembers a failed one.
type objectWriter struct {
	http.ResponseWriter
	rc  *http.ResponseController
	err error
}

func (d *objectWriter) Write(p []byte) (int, error) {
	_ = d.rc.SetWriteDeadline(time.Now().Add(writeStallTimeout))
	n, err := d.ResponseWriter.Write(p)
	if err != nil {
		d.err = err
	}
	return n, err
}

// watchedReader remembers a failed read: http.ServeContent does not report
// one, only cuts the response short.
type watchedReader struct {
	io.ReadSeeker
	err error
}

func (w *watchedReader) Read(p []byte) (int, error) {
	n, err := w.ReadSeeker.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		w.err = err
	}
	return n, err
}
