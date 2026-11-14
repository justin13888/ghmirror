package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/justin13888/ghmirror/internal/mirror"
)

// maxReadme is the largest README rendered under a directory listing.
const maxReadme = 512 << 10

const (
	modeSymlink = "120000"
	typeBlob    = "blob"
	typeTree    = "tree"
)

type crumb struct {
	Name string
	URL  string
}

type entryView struct {
	Name string
	// URL is empty for a submodule: its content is another repository.
	URL string
	// Kind is dir, file, link or submodule.
	Kind string
	Size string
}

type readmeView struct {
	Name string
	URL  string
	// HTML is rendered markdown; Text a README in any other format.
	HTML template.HTML
	Text string
	// Notice replaces the content when it is not shown.
	Notice string
}

type treeView struct {
	// Rev is the revision as the URL names it; SHA the commit it is.
	Rev        string
	SHA        string
	Crumbs     []crumb
	Entries    []entryView
	Readme     *readmeView
	CommitsURL string
	CommitURL  string
}

// crumbs links every directory on the way to p.
func crumbs(l links, rev, p string) []crumb {
	out := []crumb{{Name: "root", URL: l.Tree(rev, "")}}
	if p == "" {
		return out
	}
	dir := ""
	for seg := range strings.SplitSeq(p, "/") {
		dir = path.Join(dir, seg)
		out = append(out, crumb{Name: seg, URL: l.Tree(rev, dir)})
	}
	return out
}

// buildTree lists a directory and renders its README.
func (h *Handler) buildTree(ctx context.Context, rc *repoCtx, rev mirror.Rev, dir string) (treeView, error) {
	entries, err := rc.repo.Tree(ctx, rev.OID, dir)
	if err != nil {
		return treeView{}, err
	}
	view := treeView{
		Rev: rev.Name, SHA: rev.OID, Crumbs: crumbs(rc.links, rev.Name, dir),
		CommitsURL: rc.links.Commits(rev.Name), CommitURL: rc.links.Commit(rev.OID),
	}
	for _, e := range entries {
		full := path.Join(dir, e.Name)
		ev := entryView{Name: e.Name}
		switch {
		case e.Type == typeTree:
			ev.Kind, ev.URL = "dir", rc.links.Tree(rev.Name, full)
		case e.Type != typeBlob:
			ev.Kind = "submodule"
		case e.Mode == modeSymlink:
			ev.Kind, ev.URL = "link", rc.links.Blob(rev.Name, full)
		default:
			ev.Kind, ev.URL, ev.Size = "file", rc.links.Blob(rev.Name, full), humanSize(e.Size)
		}
		view.Entries = append(view.Entries, ev)
	}
	view.Readme, err = h.readme(ctx, rc, rev, dir)
	return view, err
}

// readme renders the README of a directory, nil when it has none.
func (h *Handler) readme(ctx context.Context, rc *repoCtx, rev mirror.Rev, dir string) (*readmeView, error) {
	entry, ok, err := rc.repo.Readme(ctx, rev.OID, dir)
	if err != nil || !ok {
		return nil, err
	}
	full := path.Join(dir, entry.Name)
	view := &readmeView{Name: entry.Name, URL: rc.links.Blob(rev.Name, full)}
	blob, err := rc.repo.Blob(ctx, rev.OID, full, maxReadme)
	switch {
	case err != nil:
		return nil, err
	case blob.TooLarge:
		view.Notice = "This README is too large to show here."
	case blob.Binary || !utf8.Valid(blob.Data):
		view.Notice = "This README is not text."
	case isMarkdown(entry.Name):
		key := fmt.Sprintf("%d\x00%s\x00%s\x00%s\x00%s", rc.row.ID, rc.links.base, blob.OID, rev.Name, dir)
		html, ok := h.markdown(ctx, key, blob.Data, mdLinks{links: rc.links, rev: rev.Name, dir: dir})
		if !ok {
			view.Text = string(blob.Data) // as written, escaped by the template
			break
		}
		view.HTML = html
	default:
		view.Text = string(blob.Data)
	}
	return view, nil
}

func isMarkdown(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown":
		return true
	}
	return false
}

func (h *Handler) tree(w http.ResponseWriter, r *http.Request, rc *repoCtx, rest string) {
	ctx := r.Context()
	rev, dir, err := rc.repo.ResolveRev(ctx, strings.TrimSuffix(rest, "/"))
	if err != nil {
		h.gitErr(w, r, "resolve revision", err)
		return
	}
	view, err := h.buildTree(ctx, rc, rev, dir)
	if errors.Is(err, mirror.ErrNotFound) {
		// Not a directory. If it is a file, this is its other address.
		if entry, statErr := rc.repo.Stat(ctx, rev.OID, dir); statErr == nil && entry.Type == typeBlob {
			// A path on this site: "/" + the repository's name from the state DB.
			http.Redirect(w, r, rc.links.Blob(rev.Name, dir), http.StatusFound) //nolint:gosec // G710: see above
			return
		}
	}
	if err != nil {
		h.gitErr(w, r, "list tree", err)
		return
	}
	title := rc.row.FullName
	if dir != "" {
		title = dir + " · " + title
	}
	h.render(w, r, http.StatusOK, "tree", page{Title: title, Repo: rc.head(), Tab: "code", Data: view})
}
