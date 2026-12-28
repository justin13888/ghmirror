package archive

import (
	"time"

	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/state"
)

// Format is the version of the document format (docs/spec/13-archive.md). A
// reader refuses a later one.
const Format = 1

// Document is one version of an issue, a pull request or a release, as it is
// stored. Exactly one of Thread and Release is set.
type Document struct {
	Format    int               `json:"format"`
	Kind      state.ArchiveKind `json:"kind"`
	RepoID    int64             `json:"repo_id"`
	FetchedAt time.Time         `json:"fetched_at"`
	Thread    *Thread           `json:"thread,omitempty"`
	Release   *Release          `json:"release,omitempty"`
}

// Thread is an issue or a pull request.
type Thread struct {
	Number      int64      `json:"number"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	State       string     `json:"state"` // open or closed; merged for a pull request that was
	StateReason string     `json:"state_reason,omitempty"`
	Author      string     `json:"author"` // empty: a deleted account
	Association string     `json:"author_association,omitempty"`
	Labels      []Label    `json:"labels,omitempty"`
	Assignees   []string   `json:"assignees,omitempty"`
	Milestone   string     `json:"milestone,omitempty"`
	Locked      bool       `json:"locked,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
	URL         string     `json:"url"`
	Pull        *Pull      `json:"pull,omitempty"`
	Comments    []Comment  `json:"comments,omitempty"`
	// Reviews and ReviewComments are those of a pull request; the latter are
	// on lines of its diff.
	Reviews        []Review  `json:"reviews,omitempty"`
	ReviewComments []Comment `json:"review_comments,omitempty"`
}

// Label is a label with its colour, six hex digits.
type Label struct {
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

// Pull is what only a pull request has.
type Pull struct {
	Draft       bool       `json:"draft,omitempty"`
	MergedAt    *time.Time `json:"merged_at,omitempty"`
	MergedBy    string     `json:"merged_by,omitempty"`
	MergeCommit string     `json:"merge_commit,omitempty"`
	Head        Branch     `json:"head"`
	Base        Branch     `json:"base"`
}

// Branch is an end of a pull request.
type Branch struct {
	Label string `json:"label"`
	SHA   string `json:"sha"`
}

// Comment is a comment; from Path on it is one on a diff.
type Comment struct {
	ID          int64     `json:"id"`
	Author      string    `json:"author"`
	Association string    `json:"author_association,omitempty"`
	Body        string    `json:"body"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Path        string    `json:"path,omitempty"`
	Line        int       `json:"line,omitempty"`
	DiffHunk    string    `json:"diff_hunk,omitempty"`
	CommitID    string    `json:"commit_id,omitempty"`
	ReviewID    int64     `json:"review_id,omitempty"`
	InReplyTo   int64     `json:"in_reply_to,omitempty"`
}

// Review is a review.
type Review struct {
	ID          int64     `json:"id"`
	Author      string    `json:"author"`
	Association string    `json:"author_association,omitempty"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id,omitempty"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// Release is a published release.
type Release struct {
	ID          int64      `json:"id"`
	Tag         string     `json:"tag"`
	Target      string     `json:"target,omitempty"`
	Name        string     `json:"name"`
	Body        string     `json:"body"`
	Prerelease  bool       `json:"prerelease,omitempty"`
	Author      string     `json:"author"`
	CreatedAt   time.Time  `json:"created_at"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
	URL         string     `json:"url"`
	Assets      []Asset    `json:"assets,omitempty"`
}

// Asset is a file of a release; its content is stored under its ID.
type Asset struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Label       string `json:"label,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
	Digest      string `json:"digest,omitempty"`
}

func login(u *github.User) string {
	if u == nil {
		return ""
	}
	return u.Login
}

// mergedState is the state of a merged pull request, which upstream calls
// closed.
const mergedState = "merged"

func threadOf(t *github.Thread, pull bool) *Thread {
	out := &Thread{
		Number: t.Number, Title: t.Title, Body: t.Body, State: t.State, StateReason: t.StateReason,
		Author: login(t.User), Association: t.Association, Locked: t.Locked,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt, ClosedAt: t.ClosedAt, URL: t.HTMLURL,
		Comments: commentsOf(t.Comments), ReviewComments: commentsOf(t.ReviewComments),
	}
	for _, l := range t.Labels {
		out.Labels = append(out.Labels, Label(l))
	}
	for _, a := range t.Assignees {
		out.Assignees = append(out.Assignees, a.Login)
	}
	if t.Milestone != nil {
		out.Milestone = t.Milestone.Title
	}
	if !pull {
		return out
	}
	out.Pull = &Pull{
		Draft: t.Draft, MergedAt: t.MergedAt, MergedBy: login(t.MergedBy),
		Head: Branch{Label: t.Head.Label, SHA: t.Head.SHA}, Base: Branch{Label: t.Base.Label, SHA: t.Base.SHA},
	}
	if t.MergedAt != nil {
		// Before that it is the commit of a trial merge, a new one each time.
		out.State, out.Pull.MergeCommit = mergedState, t.MergeCommitSHA
	}
	for _, r := range t.Reviews {
		out.Reviews = append(out.Reviews, Review{
			ID: r.ID, Author: login(r.User), Association: r.Association, State: r.State, Body: r.Body,
			CommitID: r.CommitID, SubmittedAt: r.SubmittedAt,
		})
	}
	return out
}

func commentsOf(in []github.Comment) []Comment {
	var out []Comment
	for _, c := range in {
		out = append(out, Comment{
			ID: c.ID, Author: login(c.User), Association: c.Association, Body: c.Body, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
			Path: c.Path, Line: c.Line, DiffHunk: c.DiffHunk, CommitID: c.CommitID, ReviewID: c.ReviewID, InReplyTo: c.InReplyTo,
		})
	}
	return out
}

func releaseOf(r *github.Release) *Release {
	out := &Release{
		ID: r.ID, Tag: r.TagName, Target: r.Target, Name: r.Name, Body: r.Body, Prerelease: r.Prerelease,
		Author: login(r.Author), CreatedAt: r.CreatedAt, PublishedAt: r.PublishedAt, URL: r.HTMLURL,
	}
	for _, a := range r.Assets {
		if a.State != "uploaded" {
			continue // still being uploaded, or never finished
		}
		out.Assets = append(out.Assets, Asset{
			ID: a.ID, Name: a.Name, Label: a.Label, ContentType: a.ContentType, Size: a.Size, Digest: a.Digest,
		})
	}
	return out
}

// published is the state of every release there is; a draft is not listed.
const published = "published"

// itemOf is what the index holds of a document, except its version and when
// it was fetched.
func itemOf(d *Document) state.ArchiveItem {
	if t := d.Thread; t != nil {
		return state.ArchiveItem{
			Kind: d.Kind, Number: t.Number, Title: t.Title, State: t.State, Author: t.Author, CreatedAt: t.CreatedAt,
			UpdatedAt: t.UpdatedAt, ActivityAt: t.activity(), Comments: len(t.Comments), ReviewComments: len(t.ReviewComments),
		}
	}
	title, at := d.Release.Name, d.Release.CreatedAt
	if title == "" {
		title = d.Release.Tag
	}
	if d.Release.PublishedAt != nil {
		at = *d.Release.PublishedAt
	}
	return state.ArchiveItem{
		Kind: d.Kind, Number: d.Release.ID, Title: title, State: published, Author: d.Release.Author,
		CreatedAt: at, UpdatedAt: at, ActivityAt: at,
	}
}

// activity is the newest time upstream gives anything in the thread. A review
// has only the time it was submitted.
func (t *Thread) activity() time.Time {
	at := t.UpdatedAt
	later := func(o time.Time) {
		if o.After(at) {
			at = o
		}
	}
	for _, c := range t.Comments {
		later(c.UpdatedAt)
	}
	for _, c := range t.ReviewComments {
		later(c.UpdatedAt)
	}
	return at
}
