package fakegithub

import (
	"strings"
	"time"
)

// Repo is one repository as the API reports it.
type Repo struct {
	ID       int64
	FullName string
	Private  bool
	Archived bool
	Fork     bool
}

type installation struct {
	id          int64
	account     string
	suspendedAt time.Time
	repos       []Repo
	// denied are the permissions the App was not given.
	denied []string
}

type issuedToken struct {
	installation int64
	expires      time.Time
	revoked      bool
}

// AddInstallation adds an installation of the App on an account.
func (s *Server) AddInstallation(id int64, account string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installs[id] = &installation{id: id, account: account}
	s.order = append(s.order, id)
}

// RemoveInstallation uninstalls the App: the installation and its
// repositories vanish from every listing and its tokens stop working.
func (s *Server) RemoveInstallation(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.installs, id)
	for i, v := range s.order {
		if v == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
}

// Suspend marks the installation suspended as of the fake clock's now.
func (s *Server) Suspend(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.install(id).suspendedAt = s.clock.Now()
}

// Unsuspend lifts the suspension.
func (s *Server) Unsuspend(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.install(id).suspendedAt = time.Time{}
}

// install returns the installation or fails the test; callers hold s.mu.
func (s *Server) install(id int64) *installation {
	inst, ok := s.installs[id]
	if !ok {
		s.tb.Fatalf("fakegithub: no installation %d", id)
	}
	return inst
}

// AddRepo grants the installation access to a repository.
func (s *Server) AddRepo(installationID int64, r Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst := s.install(installationID)
	inst.repos = append(inst.repos, r)
}

// take removes the repository from whichever installation has it; callers
// hold s.mu.
func (s *Server) take(repoID int64) (Repo, bool) {
	for _, inst := range s.installs {
		for i, r := range inst.repos {
			if r.ID == repoID {
				inst.repos = append(inst.repos[:i], inst.repos[i+1:]...)
				return r, true
			}
		}
	}
	return Repo{}, false
}

// RemoveRepo makes the repository disappear from the listings: deleted, or
// no longer granted to the App.
func (s *Server) RemoveRepo(repoID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.take(repoID); !ok {
		s.tb.Fatalf("fakegithub: no repository %d", repoID)
	}
}

// UpdateRepo changes a repository in place: a rename, after which the old
// name redirects as on GitHub, or a flag flip.
func (s *Server) UpdateRepo(repoID int64, change func(*Repo)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, inst := range s.installs {
		for i := range inst.repos {
			if inst.repos[i].ID == repoID {
				old := inst.repos[i].FullName
				change(&inst.repos[i])
				if !strings.EqualFold(old, inst.repos[i].FullName) {
					s.renamed[strings.ToLower(old)] = repoID
				}
				return
			}
		}
	}
	s.tb.Fatalf("fakegithub: no repository %d", repoID)
}

// TransferRepo moves the repository to another installation under a new
// name, keeping its ID.
func (s *Server) TransferRepo(repoID, toInstallation int64, fullName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.take(repoID)
	if !ok {
		s.tb.Fatalf("fakegithub: no repository %d", repoID)
	}
	r.FullName = fullName
	inst := s.install(toInstallation)
	inst.repos = append(inst.repos, r)
}

// SetTokenLifetime changes how long tokens issued from now on are valid
// (GitHub's is one hour, the default here).
func (s *Server) SetTokenLifetime(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lifetime = d
}

// RevokeTokens makes every token issued so far invalid at once, although
// the expires_at the client was given is still in the future.
func (s *Server) RevokeTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tokens {
		t.revoked = true
	}
}

// Tokens returns every token issued so far, in order.
func (s *Server) Tokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.issued...)
}

// tokenInstallation returns the installation a token is valid for right
// now; callers hold s.mu.
func (s *Server) tokenInstallation(tok string) (*installation, bool) {
	t, ok := s.tokens[tok]
	if !ok || t.revoked || !s.clock.Now().Before(t.expires) {
		return nil, false
	}
	inst, ok := s.installs[t.installation]
	if !ok || !inst.suspendedAt.IsZero() {
		return nil, false
	}
	return inst, true
}

// Authorized reports whether an HTTP Basic pair may read the repository a
// git URL path names: the username GitHub documents, a token this server
// issued that is neither expired nor revoked, and a repository its
// installation currently holds under that name.
func (s *Server) Authorized(username, password, path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, ok := s.tokenInstallation(password)
	if !ok || username != "x-access-token" {
		return false
	}
	name, _, ok := strings.Cut(strings.TrimPrefix(path, "/"), ".git")
	if !ok {
		return false
	}
	for _, r := range inst.repos {
		if strings.EqualFold(r.FullName, name) {
			return true
		}
	}
	return false
}
