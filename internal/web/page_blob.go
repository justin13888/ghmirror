package web

import (
	"errors"
	"html/template"
	"mime"
	"net/http"
	"path"
	"strconv"
	"unicode/utf8"

	"github.com/justin13888/ghmirror/internal/mirror"
)

const (
	// maxBlobShown is the largest file the blob page prints.
	maxBlobShown = 1 << 20
	// rawSniffLen is how much of a file decides its raw content type: the
	// window git uses to tell text from binary.
	rawSniffLen = 8000
)

type blobView struct {
	Rev        string
	Crumbs     []crumb
	Name       string
	Size       string
	RawURL     string
	CommitsURL string
	// SymlinkTo is the target when the entry is a symbolic link.
	SymlinkTo string
	// Notice says why the content is not shown.
	Notice string
	// Code is highlighted (or plain, numbered) source.
	Code template.HTML
}

func (h *Handler) blob(w http.ResponseWriter, r *http.Request, rc *repoCtx, rest string) {
	ctx := r.Context()
	rev, p, err := rc.repo.ResolveRev(ctx, rest)
	if err != nil {
		h.gitErr(w, r, "resolve revision", err)
		return
	}
	entry, err := rc.repo.Stat(ctx, rev.OID, p)
	if err != nil {
		h.gitErr(w, r, "stat path", err)
		return
	}
	switch entry.Type {
	case typeBlob:
	case typeTree:
		// A path on this site: "/" + the repository's name from the state DB.
		http.Redirect(w, r, rc.links.Tree(rev.Name, p), http.StatusFound) //nolint:gosec // G710: see above
		return
	default:
		h.gitErr(w, r, "stat path", mirror.ErrNotFound) // a submodule has no content here
		return
	}
	blob, err := rc.repo.Blob(ctx, rev.OID, p, maxBlobShown)
	if err != nil {
		h.gitErr(w, r, "read blob", err)
		return
	}
	view := blobView{
		Rev: rev.Name, Crumbs: crumbs(rc.links, rev.Name, path.Dir("/" + p)[1:]), Name: path.Base(p),
		Size: humanSize(blob.Size), RawURL: rc.links.Raw(rev.Name, p), CommitsURL: rc.links.Commits(rev.Name),
	}
	switch {
	case blob.TooLarge:
		view.Notice = "This file is too large to show. Download the raw file instead."
	case blob.Binary || !utf8.Valid(blob.Data):
		view.Notice = "This is a binary file. Download the raw file instead."
	case entry.Mode == modeSymlink:
		view.SymlinkTo = string(blob.Data)
	default:
		view.Code = h.code(ctx, entry.Name, blob.Data)
	}
	h.render(w, r, http.StatusOK, "blob", page{
		Title: p + " · " + rc.row.FullName, Repo: rc.head(), Tab: "code", Data: view,
	})
}

func (h *Handler) raw(w http.ResponseWriter, r *http.Request, rc *repoCtx, rest string) {
	ctx := r.Context()
	rev, p, err := rc.repo.ResolveRev(ctx, rest)
	if err != nil {
		h.gitErr(w, r, "resolve revision", err)
		return
	}
	entry, err := rc.repo.Stat(ctx, rev.OID, p)
	if err == nil && entry.Type != typeBlob {
		err = mirror.ErrNotFound
	}
	if err != nil {
		h.gitErr(w, r, "stat path", err)
		return
	}
	out := &rawWriter{w: w, name: entry.Name, size: entry.Size}
	err = rc.repo.StreamBlob(ctx, out, entry.OID)
	if err == nil {
		err = out.flush()
	}
	switch {
	case err == nil:
	case !out.started:
		h.gitErr(w, r, "stream blob", err)
	case ctx.Err() == nil && !errors.Is(err, errClientWrite):
		h.log.WarnContext(ctx, "web: raw file cut short", "repo_id", rc.row.ID, "error", err.Error())
	}
}

// errClientWrite marks a failure to write to the client, which is the
// client's doing and not worth a warning.
var errClientWrite = errors.New("write to client")

// inlineImages are the content types the raw route serves as themselves,
// so a README can show its pictures. They are raster formats a browser
// only ever decodes as an image. SVG is not among them: it is a document
// that can carry script.
var inlineImages = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// rawWriter holds back the start of a file until there is enough of it to
// choose a content type, then streams.
//
// Text is served as text/plain and everything else as a download, with
// nosniff on both (set for every response): repository content is never
// handed to the browser as HTML, SVG or anything else it would run.
type rawWriter struct {
	w       http.ResponseWriter
	name    string
	size    int64
	head    []byte
	started bool
}

func (rw *rawWriter) Write(p []byte) (int, error) {
	if !rw.started {
		rw.head = append(rw.head, p...)
		if len(rw.head) < rawSniffLen {
			return len(p), nil
		}
		return len(p), rw.flush()
	}
	stallDeadline(rw.w)
	if _, err := rw.w.Write(p); err != nil {
		return 0, errors.Join(errClientWrite, err)
	}
	return len(p), nil
}

// flush sends the headers and whatever was held back. It must be called
// once more after the last Write, for files shorter than the sniff window.
func (rw *rawWriter) flush() error {
	if rw.started {
		return nil
	}
	rw.started = true
	header := rw.w.Header()
	disposition := "attachment"
	switch detected := http.DetectContentType(rw.head); {
	case inlineImages[detected]:
		header.Set("Content-Type", detected)
		disposition = "inline"
	case !mirror.IsBinary(rw.head):
		header.Set("Content-Type", "text/plain; charset=utf-8")
		disposition = "inline"
	default:
		header.Set("Content-Type", "application/octet-stream")
	}
	if v := mime.FormatMediaType(disposition, map[string]string{"filename": rw.name}); v != "" {
		disposition = v
	}
	header.Set("Content-Disposition", disposition)
	if rw.size >= 0 {
		header.Set("Content-Length", strconv.FormatInt(rw.size, 10))
	}
	rw.w.WriteHeader(http.StatusOK)
	if _, err := rw.w.Write(rw.head); err != nil {
		return errors.Join(errClientWrite, err)
	}
	rw.head = nil
	return nil
}
