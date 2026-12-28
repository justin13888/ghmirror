package fakegithub

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// OneRepo is the endpoint template of a repository itself.
const OneRepo = "/repos/{repo}"

// DisableIssues turns the issues of a repository off. As GitHub does, their
// listings then answer without them, and an issue that is there with 410.
func (s *Server) DisableIssues(repoID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contentsOf(repoID).issuesOff = true
}

// DisablePulls turns the pull requests of a repository off: as on GitHub,
// asking for them is then a 404.
func (s *Server) DisablePulls(repoID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contentsOf(repoID).pullsOff = true
}

// disabled answers a request for what the repository has turned off, and
// reports whether it did.
func (c *contents) disabled(w http.ResponseWriter, endpoint string, id int64) bool {
	switch endpoint {
	case Issue, IssueComments:
		if c.issuesOff && slices.ContainsFunc(c.threads, func(t Thread) bool { return t.Number == id && !t.Pull }) {
			writeJSON(w, http.StatusGone, map[string]string{"message": "Issues are disabled for this repo"})
			return true
		}
	case Pulls, Pull:
		if c.pullsOff {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return true
		}
	}
	return false
}

// listed are the threads that listings contain.
func (c *contents) listed() []Thread {
	return slices.DeleteFunc(slices.Clone(c.threads), func(t Thread) bool { return c.issuesOff && !t.Pull })
}

func (c *contents) repoJSON(r Repo) map[string]any {
	return map[string]any{
		"id": r.ID, "full_name": r.FullName, "has_issues": !c.issuesOff, "has_pull_requests": !c.pullsOff,
	}
}

// redirect answers a request under a name the repository had before, and
// reports whether it did; callers hold s.mu.
func (s *Server) redirect(w http.ResponseWriter, r *http.Request, inst *installation, name string) bool {
	id, ok := s.renamed[strings.ToLower(name)]
	if !ok || !slices.ContainsFunc(inst.repos, func(r Repo) bool { return r.ID == id }) {
		return false
	}
	rest := strings.TrimPrefix(r.URL.Path, "/repos/"+name)
	w.Header().Set("Location", s.URL+"/repositories/"+strconv.FormatInt(id, 10)+rest)
	writeJSON(w, http.StatusMovedPermanently, map[string]string{"message": "Moved Permanently"})
	return true
}
