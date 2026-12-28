package fakegithub

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Endpoint templates of issues, pull requests and releases.
const (
	Issues          = "/repos/{repo}/issues"
	Issue           = "/repos/{repo}/issues/{number}"
	IssueComments   = "/repos/{repo}/issues/{number}/comments"
	AllComments     = "/repos/{repo}/issues/comments"
	Pulls           = "/repos/{repo}/pulls"
	Pull            = "/repos/{repo}/pulls/{number}"
	Reviews         = "/repos/{repo}/pulls/{number}/reviews"
	PullComments    = "/repos/{repo}/pulls/{number}/comments"
	AllPullComments = "/repos/{repo}/pulls/comments"
	Releases        = "/repos/{repo}/releases"
	OneRelease      = "/repos/{repo}/releases/{id}"
	AssetContent    = "/repos/{repo}/releases/assets/{id}"
)

// Said is a comment, a review, or a comment on a diff.
type Said struct {
	ID     int64
	Author string
	Body   string
	At     time.Time
	// State is the verdict of a review, Path the file of a diff comment.
	State string
	Path  string
}

// Thread is an issue, or a pull request with Pull.
type Thread struct {
	Number         int64
	Pull           bool
	Title, Body    string
	Author         string
	State          string // "open" when empty
	Merged         bool
	Labels         []string
	UpdatedAt      time.Time
	Comments       []Said
	Reviews        []Said
	ReviewComments []Said
}

// Asset is a file of a release.
type Asset struct {
	ID      int64
	Name    string
	Content []byte
	// Corrupt delivers other content than the digest says.
	Corrupt bool
}

// Release is a published release.
type Release struct {
	ID          int64
	Tag, Name   string
	Body        string
	PublishedAt time.Time
	Assets      []Asset
}

// contents are the issues, pull requests and releases of a repository.
type contents struct {
	threads  []Thread
	releases []Release
	// disabled: the repository has no issues.
	disabled bool
}

func (s *Server) contentsOf(repoID int64) *contents {
	if s.contents == nil {
		s.contents = map[int64]*contents{}
	}
	if s.contents[repoID] == nil {
		s.contents[repoID] = &contents{}
	}
	return s.contents[repoID]
}

// SetThread creates an issue or a pull request, or replaces it.
func (s *Server) SetThread(repoID int64, t Thread) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.contentsOf(repoID)
	c.threads = append(slices.DeleteFunc(c.threads, func(o Thread) bool { return o.Number == t.Number }), t)
}

// DeleteThread deletes an issue.
func (s *Server) DeleteThread(repoID, number int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.contentsOf(repoID)
	c.threads = slices.DeleteFunc(c.threads, func(o Thread) bool { return o.Number == number })
}

// DisableIssues turns the issues of a repository off.
func (s *Server) DisableIssues(repoID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contentsOf(repoID).disabled = true
}

// SetRelease publishes a release, or replaces it.
func (s *Server) SetRelease(repoID int64, r Release) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.contentsOf(repoID)
	c.releases = append(slices.DeleteFunc(c.releases, func(o Release) bool { return o.ID == r.ID }), r)
}

// DeleteRelease deletes a release with its assets.
func (s *Server) DeleteRelease(repoID, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.contentsOf(repoID)
	c.releases = slices.DeleteFunc(c.releases, func(o Release) bool { return o.ID == id })
}

// Deny takes a permission ("issues", "pull_requests") from an installation.
func (s *Server) Deny(installationID int64, permission string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst := s.install(installationID)
	inst.denied = append(inst.denied, permission)
}

// permissions are what the App may read; callers hold s.mu.
func (i *installation) permissions() map[string]string {
	out := map[string]string{"contents": "read", "metadata": "read", "issues": "read", "pull_requests": "read"}
	for _, d := range i.denied {
		delete(out, d)
	}
	return out
}

var (
	repoPath  = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/(.+)$`)
	pathID    = regexp.MustCompile(`/([0-9]+)(/|$)`)
	templates = []string{
		Issues, Issue, IssueComments, AllComments, Pulls, Pull, Reviews, PullComments, AllPullComments,
		Releases, OneRelease, AssetContent,
	}
)

// archiveRoute maps a request to one of the endpoints above.
func archiveRoute(r *http.Request) (endpoint, repo string, id int64) {
	m := repoPath.FindStringSubmatch(r.URL.Path)
	if m == nil || r.Method != http.MethodGet {
		return "", "", 0
	}
	rest := m[2]
	if n := pathID.FindStringSubmatch("/" + rest); n != nil {
		id, _ = strconv.ParseInt(n[1], 10, 64)
	}
	for _, t := range templates {
		text := strconv.FormatInt(id, 10)
		if strings.NewReplacer("{number}", text, "{id}", text).Replace(strings.TrimPrefix(t, "/repos/{repo}/")) == rest {
			return t, m[1], id
		}
	}
	return "", "", 0
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func user(name string) any {
	if name == "" {
		return nil // a deleted account
	}
	return map[string]any{"login": name}
}

func (t Thread) json(repo string) map[string]any {
	state := t.State
	if state == "" {
		state = "open"
	}
	kind := "issues"
	if t.Pull {
		kind = "pull"
	}
	labels := []map[string]any{}
	for _, l := range t.Labels {
		labels = append(labels, map[string]any{"name": l, "color": "ededed"})
	}
	out := map[string]any{
		"number": t.Number, "title": t.Title, "body": t.Body, "state": state, "user": user(t.Author),
		"labels": labels, "created_at": stamp(t.UpdatedAt.Add(-time.Hour)), "updated_at": stamp(t.UpdatedAt),
		"html_url": fmt.Sprintf("https://github.com/%s/%s/%d", repo, kind, t.Number),
		"comments": len(t.Comments),
	}
	if t.Pull {
		out["head"] = map[string]any{"label": "acme:work", "ref": "work", "sha": strings.Repeat("a", 40)}
		out["base"] = map[string]any{"label": "acme:main", "ref": "main", "sha": strings.Repeat("b", 40)}
		if t.Merged {
			out["merged_at"], out["merged_by"] = stamp(t.UpdatedAt), user(t.Author)
		}
	}
	return out
}

func (c Said) json(repo string, of Thread, onDiff bool) map[string]any {
	kind := "issues"
	if of.Pull {
		kind = "pull"
	}
	out := map[string]any{
		"id": c.ID, "user": user(c.Author), "body": c.Body, "created_at": stamp(c.At), "updated_at": stamp(c.At),
		"html_url": fmt.Sprintf("https://github.com/%s/%s/%d#c%d", repo, kind, of.Number, c.ID),
	}
	if onDiff {
		out["path"], out["line"], out["diff_hunk"] = c.Path, 7, "@@ -1 +1 @@\n-old\n+new"
		out["pull_request_url"] = fmt.Sprintf("https://api.github.com/repos/%s/pulls/%d", repo, of.Number)
	} else {
		out["issue_url"] = fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", repo, of.Number)
	}
	if c.State != "" {
		out["state"], out["submitted_at"] = c.State, stamp(c.At)
	}
	return out
}

func (s *Server) releaseJSON(r Release) map[string]any {
	assets := []map[string]any{}
	for _, a := range r.Assets {
		sum := sha256.Sum256(a.Content)
		assets = append(assets, map[string]any{
			"id": a.ID, "name": a.Name, "state": "uploaded", "content_type": "application/zip",
			"size": len(a.Content), "digest": "sha256:" + hex.EncodeToString(sum[:]), "download_count": len(s.calls),
		})
	}
	return map[string]any{
		"id": r.ID, "tag_name": r.Tag, "name": r.Name, "body": r.Body, "author": user("releaser"),
		"created_at": stamp(r.PublishedAt), "published_at": stamp(r.PublishedAt), "assets": assets,
		"html_url": "https://github.com/acme/releases/" + r.Tag,
	}
}

// allSaid is every comment on issues and pull requests, or on diffs, the last
// updated first.
func (c *contents) allSaid(repo string, onDiffs bool) []map[string]any {
	type entry struct {
		at   time.Time
		json map[string]any
	}
	var all []entry
	for _, t := range c.threads {
		from := t.Comments
		if onDiffs {
			from = t.ReviewComments
		}
		for _, said := range from {
			all = append(all, entry{said.At, said.json(repo, t, onDiffs)})
		}
	}
	slices.SortStableFunc(all, func(a, b entry) int { return b.at.Compare(a.at) })
	out := []map[string]any{}
	for _, e := range all {
		out = append(out, e.json)
	}
	return out
}

// archive answers the endpoints of issues, pull requests and releases, with
// the permissions GitHub asks for.
func (s *Server) archive(w http.ResponseWriter, r *http.Request, page int) {
	endpoint, name, id := archiveRoute(r)
	refuse := func(status int, message string) { writeJSON(w, status, map[string]string{"message": message}) }
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, ok := s.tokenInstallation(bearer(r))
	if !ok {
		refuse(http.StatusUnauthorized, "Bad credentials")
		return
	}
	i := slices.IndexFunc(inst.repos, func(r Repo) bool { return strings.EqualFold(r.FullName, name) })
	if i < 0 {
		refuse(http.StatusNotFound, "Not Found")
		return
	}
	c, granted := s.contentsOf(inst.repos[i].ID), inst.permissions()
	issues, pulls := granted["issues"] != "", granted["pull_requests"] != ""
	allowed := map[string]bool{
		Issues: issues, Issue: issues, AllComments: issues || pulls, IssueComments: issues || pulls,
		Pulls: pulls, Pull: pulls, Reviews: pulls, PullComments: pulls, AllPullComments: pulls,
	}
	if may, asks := allowed[endpoint]; asks && !may {
		refuse(http.StatusForbidden, "Resource not accessible by integration")
		return
	}
	if c.disabled && endpoint == Issues {
		refuse(http.StatusGone, "Issues has been disabled in this repository.")
		return
	}
	listing := func(items []map[string]any) {
		writeJSON(w, http.StatusOK, append([]map[string]any{}, pageOf(w, items, r, page)...))
	}
	said := func(t Thread, from []Said, onDiff bool) {
		var out []map[string]any
		for _, c := range from {
			out = append(out, c.json(name, t, onDiff))
		}
		listing(out)
	}
	switch endpoint {
	case Issues, Pulls:
		threads := slices.Clone(c.threads)
		slices.SortStableFunc(threads, func(a, b Thread) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
		var out []map[string]any
		for _, t := range threads {
			j := t.json(name)
			switch {
			case endpoint == Pulls && !t.Pull:
				continue
			case endpoint == Issues && t.Pull:
				j["pull_request"] = map[string]any{"url": "x"}
			}
			out = append(out, j)
		}
		listing(out)
		return
	case AllComments, AllPullComments:
		listing(c.allSaid(name, endpoint == AllPullComments))
		return
	case Releases:
		var out []map[string]any
		for _, r := range c.releases {
			out = append(out, s.releaseJSON(r))
		}
		listing(out)
		return
	case OneRelease:
		if i := slices.IndexFunc(c.releases, func(r Release) bool { return r.ID == id }); i >= 0 {
			writeJSON(w, http.StatusOK, s.releaseJSON(c.releases[i]))
			return
		}
	case AssetContent:
		for _, r := range c.releases {
			for _, a := range r.Assets {
				if a.ID == id {
					w.Header().Set("Location", s.storage.URL+"/signed/"+strconv.FormatInt(id, 10)+"?signature="+AssetSignature)
					w.WriteHeader(http.StatusFound)
					return
				}
			}
		}
	default:
		if i := slices.IndexFunc(c.threads, func(t Thread) bool { return t.Number == id }); i >= 0 {
			t := c.threads[i]
			switch endpoint {
			case IssueComments:
				said(t, t.Comments, false)
			case Reviews:
				said(t, t.Reviews, false)
			case PullComments:
				said(t, t.ReviewComments, true)
			default:
				writeJSON(w, http.StatusOK, t.json(name))
			}
			return
		}
	}
	refuse(http.StatusNotFound, "Not Found")
}
