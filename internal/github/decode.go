package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Installation is one installation of the App.
type Installation struct {
	ID int64
	// Account is the login of the user or organisation it is installed on.
	Account string
	// SuspendedAt is zero unless the installation is suspended.
	SuspendedAt time.Time
	// Permissions maps what the App may use there to "read" or "write".
	Permissions map[string]string
}

// Suspended reports whether the installation is suspended: its repositories
// cannot be listed or fetched until it is unsuspended.
func (i Installation) Suspended() bool { return !i.SuspendedAt.IsZero() }

// Repository is what a listing says about one repository.
type Repository struct {
	ID int64
	// FullName is owner/repo as GitHub spells it.
	FullName string
	Private  bool
	Archived bool
	Fork     bool
}

// decodeInstallations parses one page of GET /app/installations.
func decodeInstallations(body []byte) ([]Installation, error) {
	var raw []struct {
		ID      int64 `json:"id"`
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
		SuspendedAt *time.Time        `json:"suspended_at"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode installations: %w", err)
	}
	out := make([]Installation, 0, len(raw))
	for _, r := range raw {
		if r.ID <= 0 {
			return nil, fmt.Errorf("decode installations: invalid installation ID %d", r.ID)
		}
		inst := Installation{ID: r.ID, Account: r.Account.Login, Permissions: r.Permissions}
		if r.SuspendedAt != nil {
			inst.SuspendedAt = *r.SuspendedAt
			if inst.SuspendedAt.IsZero() {
				// Suspended at a time we cannot read is still suspended.
				inst.SuspendedAt = time.Unix(0, 0).UTC()
			}
		}
		out = append(out, inst)
	}
	return out, nil
}

// decodeRepositories parses one page of GET /installation/repositories. A
// page without total_count, or with an entry ghmirror could not track, is
// an error: guessing would make a listing look complete when it is not.
func decodeRepositories(body []byte) (total int, repos []Repository, err error) {
	var raw struct {
		TotalCount   *int `json:"total_count"`
		Repositories []struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
			Private  bool   `json:"private"`
			Archived bool   `json:"archived"`
			Fork     bool   `json:"fork"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return 0, nil, fmt.Errorf("decode repositories: %w", err)
	}
	if raw.TotalCount == nil || *raw.TotalCount < 0 {
		return 0, nil, errors.New("decode repositories: total_count is missing or negative")
	}
	repos = make([]Repository, 0, len(raw.Repositories))
	for _, r := range raw.Repositories {
		if r.ID <= 0 || !ValidFullName(r.FullName) {
			return 0, nil, fmt.Errorf("decode repositories: invalid repository %d %q", r.ID, r.FullName)
		}
		repos = append(repos, Repository{
			ID: r.ID, FullName: r.FullName, Private: r.Private, Archived: r.Archived, Fork: r.Fork,
		})
	}
	return *raw.TotalCount, repos, nil
}

// decodeToken parses the answer of POST .../access_tokens.
func decodeToken(body []byte) (token string, expires time.Time, err error) {
	var raw struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	// The body holds the token: the decoding error must not quote it.
	if json.Unmarshal(body, &raw) != nil {
		return "", time.Time{}, errors.New("decode installation token: malformed response")
	}
	if raw.Token == "" || raw.ExpiresAt.IsZero() || strings.ContainsAny(raw.Token, "\r\n\x00") {
		return "", time.Time{}, errors.New("decode installation token: token or expires_at is missing")
	}
	return raw.Token, raw.ExpiresAt, nil
}

// ValidFullName reports whether name is an owner/repo pair made only of the
// characters GitHub allows in them. The name becomes part of the remote URL,
// so nothing else is let through.
func ValidFullName(name string) bool {
	owner, repo, ok := strings.Cut(name, "/")
	return ok && validSegment(owner) && validSegment(repo)
}

func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 255 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}
