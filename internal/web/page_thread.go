package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html/template"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/archive"
)

const (
	// proseTime and proseBytes bound the markdown of one page together: what
	// comes after either is shown as it was written.
	proseTime  = 4 * time.Second
	proseBytes = 4 << 20
	// hunkLines is how much of a diff is shown above a comment on it.
	hunkLines = 12
)

// prose is something a person wrote upstream: HTML, or Text where that could
// not be made.
type prose struct {
	HTML template.HTML
	Text string
}

// proseWriter renders the texts of one page.
type proseWriter struct {
	h    *Handler
	ctx  context.Context //nolint:containedctx // lives as long as the request it is made in
	left int
}

func (h *Handler) proseWriter(ctx context.Context) (*proseWriter, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, proseTime)
	return &proseWriter{h: h, ctx: ctx, left: proseBytes}, cancel
}

func (p *proseWriter) render(s string) prose {
	if strings.TrimSpace(s) == "" {
		return prose{}
	}
	if p.left <= 0 || p.ctx.Err() != nil {
		return prose{Text: s}
	}
	// It has no links into a repository, so the text alone decides.
	sum := sha256.Sum256([]byte(s))
	html, ok := p.h.markdown(p.ctx, "foreign\x00"+hex.EncodeToString(sum[:]), []byte(s), mdLinks{foreign: true})
	if p.left -= len(html); !ok || p.left < 0 {
		return prose{Text: s}
	}
	return prose{HTML: html}
}

// said is one entry below the first text of a thread.
type said struct {
	Author, Role string
	// Did is what the author did: commented, approved these changes.
	Did  string
	When timeView
	// Path and Hunk are where in the diff a comment is.
	Path string
	Line int
	Hunk string
	Body prose

	at  time.Time
	raw string
}

type threadView struct {
	archivedHead
	*archive.Thread

	Created, Closed, Merged timeView
	Body                    prose
	Said                    []said
	Pager                   pagerView
}

func (h *Handler) thread(w http.ResponseWriter, r *http.Request, rc *repoCtx, head archivedHead, t *archive.Thread, self string) {
	head.Upstream = t.URL
	v := threadView{archivedHead: head, Thread: t, Created: h.when(t.CreatedAt)}
	if t.ClosedAt != nil {
		v.Closed = h.when(*t.ClosedAt)
	}
	if t.Pull != nil && t.Pull.MergedAt != nil {
		v.Merged = h.when(*t.Pull.MergedAt)
	}
	all := timeline(t)
	n := pageParam(r, len(all)/storageRows+1)
	v.Said, v.Pager = pageOf(all[min((n-1)*storageRows, len(all)):], self, n)
	write, cancel := h.proseWriter(r.Context())
	defer cancel()
	v.Body = write.render(t.Body)
	for i := range v.Said {
		s := &v.Said[i]
		s.When, s.Body = h.when(s.at), write.render(s.raw)
	}
	h.render(w, r, http.StatusOK, "thread", page{Title: t.Title + " · " + rc.row.FullName, Repo: rc.head(), Tab: head.Page.Keyword, Data: v})
}

// verdicts says what a review came to.
var verdicts = map[string]string{
	"APPROVED": "approved these changes", "CHANGES_REQUESTED": "requested changes", "DISMISSED": "reviewed (dismissed since)",
}

// timeline puts comments, reviews and comments on the diff in the order they
// were made.
func timeline(t *archive.Thread) []said {
	var out []said
	comment := func(c archive.Comment, did string) {
		lines := strings.Split(c.DiffHunk, "\n")
		out = append(out, said{
			Author: c.Author, Role: role(c.Association), Did: did, Path: c.Path, Line: c.Line,
			Hunk: strings.Join(lines[max(len(lines)-hunkLines, 0):], "\n"), at: c.CreatedAt, raw: c.Body,
		})
	}
	for _, c := range t.Comments {
		comment(c, "commented")
	}
	for _, r := range t.Reviews {
		did := verdicts[r.State]
		if did == "" {
			if strings.TrimSpace(r.Body) == "" {
				continue // it only holds comments on the diff
			}
			did = "reviewed"
		}
		out = append(out, said{Author: r.Author, Role: role(r.Association), Did: did, at: r.SubmittedAt, raw: r.Body})
	}
	for _, c := range t.ReviewComments {
		did := "commented on the diff"
		if c.InReplyTo != 0 {
			did, c.DiffHunk = "replied on the diff", ""
		}
		comment(c, did)
	}
	slices.SortStableFunc(out, func(a, b said) int { return a.at.Compare(b.at) })
	return out
}

func role(association string) string {
	if association == "NONE" {
		return ""
	}
	return strings.ToLower(strings.ReplaceAll(association, "_", " "))
}

type assetRow struct {
	Name, Label, Size, Digest string
	// URL is empty while there is no copy; Notice says why.
	URL    string
	Notice string
}

type releaseView struct {
	archivedHead
	*archive.Release

	Published timeView
	Body      prose
	Files     []assetRow
}

func (h *Handler) release(w http.ResponseWriter, r *http.Request, rc *repoCtx, head archivedHead, rel *archive.Release) {
	assets, err := h.state.ArchiveAssets(r.Context(), rc.row.ID)
	if err != nil {
		h.internal(w, r, "read the archive", err)
		return
	}
	head.Upstream = rel.URL
	v := releaseView{archivedHead: head, Release: rel}
	if rel.PublishedAt != nil {
		v.Published = h.when(*rel.PublishedAt)
	}
	for _, a := range rel.Assets {
		row := assetRow{Name: a.Name, Label: a.Label, Size: humanSize(a.Size), Digest: a.Digest}
		switch have, ok := assets[a.ID]; {
		case !ok:
			row.Notice = "past the retention window and gone"
		case !have.StoredAt.IsZero():
			row.URL = rc.links.Asset(a.ID)
		case have.LastError != "":
			row.Notice = "not fetched: " + truncate(have.LastError, maxErrorShown)
		default:
			row.Notice = "not fetched yet"
		}
		v.Files = append(v.Files, row)
	}
	write, cancel := h.proseWriter(r.Context())
	defer cancel()
	v.Body = write.render(rel.Body)
	name := rel.Name
	if name == "" {
		name = rel.Tag
	}
	h.render(w, r, http.StatusOK, "release", page{Title: name + " · " + rc.row.FullName, Repo: rc.head(), Tab: head.Page.Keyword, Data: v})
}
