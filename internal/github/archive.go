package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// The endpoints of what is archived next to a repository
// (docs/spec/13-archive.md), as templates for metrics, spans and errors.
const (
	epRepo           = "/repos/{repo}"
	epIssues         = "/repos/{repo}/issues"
	epIssue          = "/repos/{repo}/issues/{number}"
	epIssueComments  = "/repos/{repo}/issues/{number}/comments"
	epAllComments    = "/repos/{repo}/issues/comments"
	epPulls          = "/repos/{repo}/pulls"
	epPull           = "/repos/{repo}/pulls/{number}"
	epReviews        = "/repos/{repo}/pulls/{number}/reviews"
	epPullComments   = "/repos/{repo}/pulls/{number}/comments"
	epAllPullComment = "/repos/{repo}/pulls/comments"
	epReleases       = "/repos/{repo}/releases"
	epRelease        = "/repos/{repo}/releases/{id}"
	epAsset          = "/repos/{repo}/releases/assets/{id}" //nolint:gosec // G101: a path, not a credential
)

// ErrGone means that upstream does not have an issue, pull request, release or
// asset where it was asked for. That is so of everything in a repository that
// was renamed, or has turned issues off: only Client.Features tells that from
// a deletion, or a move to another repository.
var ErrGone = errors.New("github: gone")

// RepoRef is a repository and the installation whose token reads it.
type RepoRef struct {
	Installation int64
	FullName     string
}

// User is an account; Login is empty for one that has been deleted.
type User struct {
	Login string `json:"login"`
}

// Label is a label of an issue or a pull request.
type Label struct {
	Name  string `json:"name"`
	Color string `json:"color"`
}

// Comment is a comment on an issue or a pull request, or, with Path, on a
// line of the diff of one.
type Comment struct {
	ID          int64     `json:"id"`
	User        *User     `json:"user"`
	Association string    `json:"author_association"`
	Body        string    `json:"body"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`

	ReviewID  int64  `json:"pull_request_review_id"`
	InReplyTo int64  `json:"in_reply_to_id"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	DiffHunk  string `json:"diff_hunk"`
	CommitID  string `json:"commit_id"`

	HTMLURL  string `json:"html_url"`
	IssueURL string `json:"issue_url"`
	PullURL  string `json:"pull_request_url"`
}

// Review is a review of a pull request.
type Review struct {
	ID          int64     `json:"id"`
	User        *User     `json:"user"`
	Association string    `json:"author_association"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// Branch is an end of a pull request.
type Branch struct {
	Label string `json:"label"`
	Ref   string `json:"ref"`
	SHA   string `json:"sha"`
}

// Thread is an issue or a pull request with everything said on it.
type Thread struct {
	Number      int64   `json:"number"`
	Title       string  `json:"title"`
	Body        string  `json:"body"`
	State       string  `json:"state"`
	StateReason string  `json:"state_reason"`
	Locked      bool    `json:"locked"`
	User        *User   `json:"user"`
	Association string  `json:"author_association"`
	Labels      []Label `json:"labels"`
	Assignees   []User  `json:"assignees"`
	Milestone   *struct {
		Title string `json:"title"`
	} `json:"milestone"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	HTMLURL   string     `json:"html_url"`

	// Of a pull request only.
	Draft          bool       `json:"draft"`
	MergedAt       *time.Time `json:"merged_at"`
	MergedBy       *User      `json:"merged_by"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	Head           Branch     `json:"head"`
	Base           Branch     `json:"base"`

	Comments       []Comment `json:"-"`
	Reviews        []Review  `json:"-"`
	ReviewComments []Comment `json:"-"`
}

// Release is a published release.
type Release struct {
	ID          int64      `json:"id"`
	TagName     string     `json:"tag_name"`
	Target      string     `json:"target_commitish"`
	Name        string     `json:"name"`
	Body        string     `json:"body"`
	Draft       bool       `json:"draft"`
	Prerelease  bool       `json:"prerelease"`
	Author      *User      `json:"author"`
	CreatedAt   time.Time  `json:"created_at"`
	PublishedAt *time.Time `json:"published_at"`
	HTMLURL     string     `json:"html_url"`
	Assets      []Asset    `json:"assets"`
}

// Asset is a file of a release. An uploaded file never changes under its ID.
type Asset struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Label       string `json:"label"`
	State       string `json:"state"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	// Digest is "sha256:<hex>"; empty for files older than the field.
	Digest string `json:"digest"`
}

// ThreadRef is what a listing says about an issue or a pull request.
type ThreadRef struct {
	Number    int64
	UpdatedAt time.Time
	// Pull: the issue listing contains the pull requests too.
	Pull bool
}

// CommentRef is what a listing says about a comment.
type CommentRef struct {
	Thread    int64
	UpdatedAt time.Time
	Pull      bool
}

// Threads lists the issues (among them pull requests) or the pull requests
// of a repository in any state, the last updated first, a page at a time
// until page returns false. In that order an entry that changes meanwhile is
// listed twice at worst.
func (c *Client) Threads(ctx context.Context, r RepoRef, pulls bool, page func([]ThreadRef) (bool, error)) error {
	endpoint := epIssues
	if pulls {
		endpoint = epPulls
	}
	return walk(ctx, c, r, endpoint, 0, "state=all&sort=updated&direction=desc", func(items []struct {
		Number    int64           `json:"number"`
		UpdatedAt time.Time       `json:"updated_at"`
		Pull      json.RawMessage `json:"pull_request"`
	},
	) (bool, error) {
		refs := make([]ThreadRef, 0, len(items))
		for _, i := range items {
			if i.Number <= 0 || i.UpdatedAt.IsZero() {
				return false, fmt.Errorf("github: %s: an entry without a number or a time", endpoint)
			}
			refs = append(refs, ThreadRef{Number: i.Number, UpdatedAt: i.UpdatedAt, Pull: pulls || len(i.Pull) > 0})
		}
		return page(refs)
	})
}

// CommentRefs lists the comments of all issues and pull requests of a
// repository, or those on the diffs of its pull requests, like Threads.
func (c *Client) CommentRefs(ctx context.Context, r RepoRef, onDiffs bool, page func([]CommentRef) (bool, error)) error {
	endpoint := epAllComments
	if onDiffs {
		endpoint = epAllPullComment
	}
	return walk(ctx, c, r, endpoint, 0, "sort=updated&direction=desc", func(items []Comment) (bool, error) {
		refs := make([]CommentRef, 0, len(items))
		for _, i := range items {
			of := i.IssueURL
			if onDiffs {
				of = i.PullURL
			}
			number, err := strconv.ParseInt(path.Base(of), 10, 64)
			if err != nil || number <= 0 || i.UpdatedAt.IsZero() {
				return false, fmt.Errorf("github: %s: a comment without an issue or a time", endpoint)
			}
			refs = append(refs, CommentRef{Thread: number, UpdatedAt: i.UpdatedAt, Pull: onDiffs || onPull(i.HTMLURL)})
		}
		return page(refs)
	})
}

// onPull reports whether the page of a comment is that of a pull request:
// <host>/<owner>/<repo>/pull/<number>, where the names may be "pull" too.
func onPull(page string) bool {
	u, err := url.Parse(page)
	return err == nil && path.Base(path.Dir(u.Path)) == "pull"
}

// Thread returns an issue or a pull request with its comments and reviews,
// or ErrGone.
func (c *Client) Thread(ctx context.Context, r RepoRef, pull bool, number int64) (*Thread, error) {
	endpoint := epIssue
	if pull {
		endpoint = epPull
	}
	var t Thread
	if err := c.one(ctx, r, endpoint, number, &t); err != nil {
		return nil, err
	}
	if t.Number != number || t.UpdatedAt.IsZero() {
		return nil, fmt.Errorf("github: %s: the answer is about something else", endpoint)
	}
	var err error
	if t.Comments, err = all[Comment](ctx, c, r, epIssueComments, number); err != nil || !pull {
		return &t, err
	}
	if t.Reviews, err = all[Review](ctx, c, r, epReviews, number); err != nil {
		return nil, err
	}
	if t.ReviewComments, err = all[Comment](ctx, c, r, epPullComments, number); err != nil {
		return nil, err
	}
	return &t, nil
}

// Releases lists the published releases of a repository with their assets.
func (c *Client) Releases(ctx context.Context, r RepoRef) ([]Release, error) {
	return all[Release](ctx, c, r, epReleases, 0)
}

// HasRelease reports whether a release is still there.
func (c *Client) HasRelease(ctx context.Context, r RepoRef, id int64) (bool, error) {
	var out Release
	err := c.one(ctx, r, epRelease, id, &out)
	if errors.Is(err, ErrGone) {
		return false, nil
	}
	return err == nil, err
}

// one decodes a single object; one that is not there is ErrGone.
func (c *Client) one(ctx context.Context, r RepoRef, endpoint string, id int64, out any) error {
	res, err := c.repoCall(ctx, r, endpoint, id, "")
	switch {
	case isStatus(err, http.StatusNotFound), isStatus(err, http.StatusGone), isStatus(err, http.StatusMovedPermanently):
		return fmt.Errorf("%w: %w", ErrGone, err)
	case err != nil:
		return err
	}
	if err := json.Unmarshal(res.body, out); err != nil {
		return fmt.Errorf("github: %s: decode: %w", endpoint, err)
	}
	return nil
}

// all collects a whole listing.
func all[T any](ctx context.Context, c *Client, r RepoRef, endpoint string, id int64) ([]T, error) {
	var out []T
	err := walk(ctx, c, r, endpoint, id, "", func(items []T) (bool, error) {
		out = append(out, items...)
		return true, nil
	})
	return out, err
}

// walk follows a listing until it ends or page returns false. Only the query
// of the next page is taken from the Link header: long listings go on by
// cursor rather than by number, and the token goes nowhere else.
func walk[T any](ctx context.Context, c *Client, r RepoRef, endpoint string, id int64, query string, page func([]T) (bool, error)) error {
	query = strings.TrimPrefix(query+"&per_page="+strconv.Itoa(perPage), "&")
	for range maxPages {
		res, err := c.repoCall(ctx, r, endpoint, id, query)
		if err != nil {
			return err
		}
		var items []T
		if err := json.Unmarshal(res.body, &items); err != nil {
			return fmt.Errorf("github: %s: decode: %w", endpoint, err)
		}
		more, err := page(items)
		if err != nil || !more || !res.next {
			return err
		}
		if res.nextQuery == "" || res.nextQuery == query {
			return fmt.Errorf("%w: %s: the next page is not named", ErrIncomplete, endpoint)
		}
		query = res.nextQuery
	}
	return fmt.Errorf("%w: %s: more than %d pages", ErrIncomplete, endpoint, maxPages)
}

// repoCall requests something of a repository. It leaves a part of the quota
// to discovery, and does not follow redirects: they lead to another
// repository.
func (c *Client) repoCall(ctx context.Context, r RepoRef, endpoint string, id int64, query string) (reply, error) {
	target, err := repoPath(r, endpoint, id)
	if err != nil {
		return reply{}, err
	}
	if query != "" {
		target += "?" + query
	}
	if err := c.spare(r); err != nil {
		return reply{}, err
	}
	tok, err := c.Token(ctx, r.Installation)
	if err != nil {
		return reply{}, err
	}
	res, _, err := c.installationCall(ctx, r.Installation, call{
		method: http.MethodGet, endpoint: endpoint, path: target, bearer: tok, direct: true,
	})
	return res, err
}

// spare refuses a request that can wait while little of the quota is left.
func (c *Client) spare(r RepoRef) error {
	scope := ScopeInstallation(r.Installation)
	if until := c.limiter.scarce(c.clock.Now(), scope); !until.IsZero() {
		return &RateLimitError{Until: until, Scope: scope}
	}
	return nil
}

func repoPath(r RepoRef, endpoint string, id int64) (string, error) {
	if !ValidFullName(r.FullName) {
		return "", errors.New("github: invalid repository name")
	}
	text := strconv.FormatInt(id, 10)
	return strings.NewReplacer("{repo}", r.FullName, "{number}", text, "{id}", text).Replace(endpoint), nil
}

// nextQuery returns the query of the next page a Link header names.
func nextQuery(h http.Header) string {
	for _, v := range h.Values("Link") {
		for part := range strings.SplitSeq(v, ",") {
			target, params, _ := strings.Cut(part, ">")
			if !strings.Contains(params, `rel="next"`) {
				continue
			}
			if u, err := url.Parse(strings.TrimLeft(target, " <")); err == nil {
				return u.RawQuery
			}
		}
	}
	return ""
}
