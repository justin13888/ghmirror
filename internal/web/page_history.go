package web

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/mirror"
)

const (
	// snapshotsPerPage is the length of one page of the timeline.
	snapshotsPerPage = 50
	// maxHistoryPage bounds ?page= on the timeline.
	maxHistoryPage = 2000
)

type changeView struct {
	Kind   mirror.ChangeKind
	Ref    string
	Old    string
	OldURL string
	New    string
	NewURL string
	// Archive is the ref that keeps the discarded tip; Fetch the command
	// that brings it back. Both are empty once retention removed it.
	Archive string
	Fetch   string
	// Gone is true when the discarded tip is no longer kept.
	Gone bool
}

type snapshotRow struct {
	When    timeView
	URL     string
	Expired bool
	Changes []changeView
}

type historyView struct {
	Rows    []snapshotRow
	Page    int
	PrevURL string
	NextURL string
}

func (h *Handler) history(w http.ResponseWriter, r *http.Request, rc *repoCtx) {
	ctx := r.Context()
	n := pageParam(r, maxHistoryPage)
	snaps, err := rc.repo.SnapshotsPage(ctx, (n-1)*snapshotsPerPage, snapshotsPerPage+1)
	if err != nil {
		h.gitErr(w, r, "read snapshot log", err)
		return
	}
	archives, err := rc.repo.Archives(ctx)
	if err != nil {
		h.gitErr(w, r, "list archive refs", err)
		return
	}
	kept := map[string]bool{}
	for _, a := range archives {
		kept[a.Ref] = true
	}
	view := historyView{Page: n}
	if n > 1 {
		view.PrevURL = paged(rc.links.History(), n-1)
	}
	if len(snaps) > snapshotsPerPage {
		snaps = snaps[:snapshotsPerPage]
		if n < maxHistoryPage {
			view.NextURL = paged(rc.links.History(), n+1)
		}
	}
	clone := rc.links.Clone(h.publicURL)
	for _, s := range snaps {
		row := snapshotRow{When: h.when(s.Time), URL: rc.links.Snapshot(s.Time), Expired: s.Expired}
		for _, c := range s.Changes {
			cv := changeView{Kind: c.Kind, Ref: shortRef(c.Ref), Old: c.Old, New: c.New}
			if c.New != "" {
				cv.NewURL = rc.links.Commit(c.New)
			}
			switch {
			case c.Archive == "":
				// Nothing was discarded: the old tip is still in history.
				if c.Old != "" {
					cv.OldURL = rc.links.Commit(c.Old)
				}
			case kept[c.Archive]:
				cv.OldURL = rc.links.Commit(c.Old)
				cv.Archive, cv.Fetch = c.Archive, "git fetch "+shellQuote(clone)+" "+shellQuote(c.Archive)
			default:
				cv.Gone = true
			}
			row.Changes = append(row.Changes, cv)
		}
		view.Rows = append(view.Rows, row)
	}
	h.render(w, r, http.StatusOK, "history", page{
		Title: "History · " + rc.row.FullName, Repo: rc.head(), Tab: "history", Data: view,
	})
}

type snapshotRef struct {
	Name    string
	SHA     string
	TreeURL string
	LogURL  string
}

type snapshotView struct {
	// Asked is the time in the URL; Observed when the snapshot in effect
	// then was taken.
	Asked     timeView
	Observed  timeView
	Head      string
	Refs      []snapshotRef
	Expired   bool
	BundleURL string
	// Clone is the command that turns the bundle into a repository.
	Clone string
}

func (h *Handler) snapshot(w http.ResponseWriter, r *http.Request, rc *repoCtx, rest string) {
	ts, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || ts < 0 || strconv.FormatInt(ts, 10) != rest {
		h.notFound(w, r)
		return
	}
	at := time.Unix(ts, 0).UTC()
	refs, snap, err := rc.repo.RefsAt(r.Context(), at)
	if errors.Is(err, mirror.ErrBeforeFirstSnapshot) {
		h.fail(w, r, http.StatusNotFound, "No snapshot", "Nothing had been observed in this repository at that time.")
		return
	}
	if err != nil {
		h.gitErr(w, r, "read snapshot", err)
		return
	}
	view := snapshotView{Asked: h.when(at), Observed: h.when(snap.Time), Head: shortRef(refs.Head), Expired: snap.Expired}
	for _, name := range refs.Names() {
		sha := refs.Refs[name]
		// By SHA: the refs may point elsewhere today, or be gone.
		view.Refs = append(view.Refs, snapshotRef{
			Name: shortRef(name), SHA: sha, TreeURL: rc.links.Tree(sha, ""), LogURL: rc.links.Commits(sha),
		})
	}
	if !snap.Expired && len(refs.Refs) > 0 {
		view.BundleURL = rc.links.Bundle(snap.Time)
		view.Clone = "git clone " + shellQuote(bundleName(rc.row.FullName, snap.Time))
	}
	h.render(w, r, http.StatusOK, "snapshot", page{
		Title: "Snapshot · " + rc.row.FullName, Repo: rc.head(), Tab: "history", Data: view,
	})
}

// bundleName is the download's file name: the repository and the moment,
// from characters that are safe in any file system and shell.
func bundleName(fullName string, t time.Time) string {
	var b strings.Builder
	for _, c := range fullName {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b.WriteRune(c)
		default:
			b.WriteByte('-')
		}
	}
	return fmt.Sprintf("%s-%s.bundle", strings.TrimLeft(b.String(), ".-"), t.UTC().Format("20060102T150405Z"))
}

// bundle streams a git bundle of the ref map at ?at=. Nothing is written
// to the mirror: the bundle is assembled from object IDs (mirror.Bundle).
func (h *Handler) bundle(w http.ResponseWriter, r *http.Request, rc *repoCtx) {
	at, err := time.Parse(time.RFC3339, r.URL.Query().Get("at"))
	if err != nil {
		h.fail(w, r, http.StatusBadRequest, "Bad time", "The at parameter must be an RFC 3339 time, such as 2026-01-02T15:04:05Z.")
		return
	}
	select {
	case h.bundles <- struct{}{}:
		defer func() { <-h.bundles }()
	default:
		w.Header().Set("Retry-After", "10")
		h.fail(w, r, http.StatusServiceUnavailable, "Busy",
			"Too many bundles are being prepared right now. Try again in a moment.")
		return
	}
	ctx := r.Context()
	out := &lazyWriter{w: w, header: func(header http.Header) {
		header.Set("Content-Type", "application/octet-stream")
		header.Set("Content-Disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": bundleName(rc.row.FullName, at)}))
	}}
	err = rc.repo.Bundle(ctx, out, at)
	switch {
	case err == nil:
	case out.started:
		// The client holds a truncated bundle; git will refuse it.
		if ctx.Err() == nil {
			h.log.WarnContext(ctx, "web: bundle cut short", "repo_id", rc.row.ID, "error", err.Error())
		}
	case errors.Is(err, mirror.ErrBeforeFirstSnapshot):
		h.fail(w, r, http.StatusNotFound, "No snapshot", "Nothing had been observed in this repository at that time.")
	case errors.Is(err, mirror.ErrSnapshotExpired):
		h.fail(w, r, http.StatusGone, "Snapshot expired",
			"History this snapshot refers to was removed after the retention window, so it cannot be bundled.")
	case errors.Is(err, mirror.ErrEmptySnapshot):
		h.fail(w, r, http.StatusNotFound, "Empty snapshot", "The repository had no refs at that time; there is nothing to bundle.")
	default:
		h.gitErr(w, r, "bundle", err)
	}
}

// lazyWriter sends the download headers with the first byte, so a failure
// before any output can still be an error page.
type lazyWriter struct {
	w       http.ResponseWriter
	header  func(http.Header)
	started bool
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		l.header(l.w.Header())
		l.w.WriteHeader(http.StatusOK)
	}
	stallDeadline(l.w)
	return l.w.Write(p)
}

// writeStallTimeout is how long one write of a download may block before
// the transfer is abandoned.
const writeStallTimeout = 5 * time.Minute

// stallDeadline renews the write deadline of a streaming response, so a
// client that stops reading fails the next write instead of holding a git
// child (and a bundle slot) for as long as it keeps the socket open.
func stallDeadline(w http.ResponseWriter) {
	// Not every ResponseWriter has deadlines (tests); nothing to do then.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeStallTimeout))
}
