package web

import (
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

// links builds the URLs of one repository's pages. Every piece taken from
// a repository (ref names, file names) is percent-encoded per segment, so
// whatever a name contains it stays inside its route.
type links struct {
	base string
	// name is "owner/name[~id]", for the clone URL.
	name string
}

// newLinks addresses the repository by its current name, with the ID
// attached when the request used one (or must: an expired repository
// resolves no other way).
func newLinks(row state.Repo, byID bool) links {
	name := row.FullName
	if byID || row.Status == state.StatusExpired {
		name += "~" + strconv.FormatInt(row.ID, 10)
	}
	return links{base: "/" + escapePath(name), name: name}
}

// escapePath percent-encodes each segment of a slash-separated path.
func escapePath(p string) string {
	seg := strings.Split(p, "/")
	for i, s := range seg {
		seg[i] = url.PathEscape(s)
	}
	return strings.Join(seg, "/")
}

func (l links) Home() string    { return l.base }
func (l links) Refs() string    { return l.base + "/-/refs" }
func (l links) History() string { return l.base + "/-/history" }
func (l links) Storage() string { return l.base + "/-/storage" }

func (l links) at(kind, rev, p string) string {
	u := l.base + "/-/" + kind + "/" + escapePath(rev)
	if p != "" {
		u += "/" + escapePath(p)
	}
	return u
}

func (l links) Tree(rev, p string) string { return l.at("tree", rev, p) }
func (l links) Blob(rev, p string) string { return l.at("blob", rev, p) }
func (l links) Raw(rev, p string) string  { return l.at("raw", rev, p) }
func (l links) Commits(rev string) string { return l.at("commits", rev, "") }
func (l links) Commit(sha string) string  { return l.base + "/-/commit/" + url.PathEscape(sha) }
func (l links) Snapshot(t time.Time) string {
	return l.base + "/-/snapshot/" + strconv.FormatInt(t.Unix(), 10)
}

func (l links) Bundle(t time.Time) string {
	return l.base + "/-/bundle?at=" + url.QueryEscape(t.UTC().Format(time.RFC3339))
}

// Archive is the listing with the keyword (issues, pulls, releases), Archived
// the page of one of what it lists.
func (l links) Archive(keyword string) string { return l.base + "/-/" + keyword }
func (l links) Archived(keyword string, number int64) string {
	return l.Archive(keyword) + "/" + strconv.FormatInt(number, 10)
}
func (l links) Asset(id int64) string { return l.Archived("asset", id) }

// Clone is the URL `git clone` takes.
func (l links) Clone(publicURL string) string {
	return publicURL + "/" + escapePath(l.name) + ".git"
}

// paged adds page=N to the query of a URL.
func paged(u string, n int) string {
	if n <= 1 {
		return u
	}
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + "page=" + strconv.Itoa(n)
}

// splitName returns the owner of a repository in lower case, and its own name.
func splitName(fullName string) (owner, name string) {
	owner, name, _ = strings.Cut(fullName, "/")
	return strings.ToLower(owner), name
}
