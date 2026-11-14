package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

const (
	// perPage is the page size, GitHub's maximum.
	perPage = 100
	// maxPages bounds a listing against a server that always names a next
	// page.
	maxPages = 10000
)

func pageQuery(page int) string {
	return "?per_page=" + strconv.Itoa(perPage) + "&page=" + strconv.Itoa(page)
}

// installationsCount asks GET /app how many installations the App has.
func (c *Client) installationsCount(ctx context.Context) (int, error) {
	out, err := c.appCall(ctx, http.MethodGet, epApp, epApp)
	if err != nil {
		return 0, err
	}
	var app struct {
		Count *int `json:"installations_count"`
	}
	if err := json.Unmarshal(out.body, &app); err != nil {
		return 0, fmt.Errorf("github: decode app: %w", err)
	}
	if app.Count == nil || *app.Count < 0 {
		return 0, errors.New("github: decode app: installations_count is missing or negative")
	}
	return *app.Count, nil
}

// Installations lists every installation of the App. The listing is
// complete or it is an error: pages are followed while the Link header
// names a next one, and the number of distinct installations must equal
// installations_count of GET /app, else it is ErrIncomplete.
func (c *Client) Installations(ctx context.Context) ([]Installation, error) {
	want, err := c.installationsCount(ctx)
	if err != nil {
		return nil, fmt.Errorf("list installations: %w", err)
	}
	seen := map[int64]bool{}
	var out []Installation
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("%w: more than %d pages of installations", ErrIncomplete, maxPages)
		}
		res, err := c.appCall(ctx, http.MethodGet, epInstallations, epInstallations+pageQuery(page))
		if err != nil {
			return nil, fmt.Errorf("list installations (page %d): %w", page, err)
		}
		items, err := decodeInstallations(res.body)
		if err != nil {
			return nil, fmt.Errorf("github: page %d: %w", page, err)
		}
		for _, inst := range items {
			if !seen[inst.ID] {
				seen[inst.ID] = true
				out = append(out, inst)
			}
		}
		if !res.next {
			break
		}
	}
	if len(out) != want {
		return nil, fmt.Errorf("%w: collected %d installations, the App has %d", ErrIncomplete, len(out), want)
	}
	return out, nil
}

// Repositories lists every repository the installation can read. The
// listing is complete or it is an error: pages are followed while the Link
// header names a next one, every page must return 200 and report the same
// total_count, and the number of distinct repository IDs collected must
// equal it. Anything else is ErrIncomplete (or the request's own error),
// never a short or empty slice.
func (c *Client) Repositories(ctx context.Context, installationID int64) ([]Repository, error) {
	tok, err := c.Token(ctx, installationID)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var out []Repository
	want := 0
	for page := 1; ; page++ {
		if page > maxPages {
			return nil, fmt.Errorf("%w: installation %d: more than %d pages", ErrIncomplete, installationID, maxPages)
		}
		var res reply
		if res, tok, err = c.repositoryPage(ctx, installationID, tok, page); err != nil {
			return nil, fmt.Errorf("list repositories of installation %d (page %d): %w", installationID, page, err)
		}
		total, repos, err := decodeRepositories(res.body)
		if err != nil {
			return nil, fmt.Errorf("github: installation %d, page %d: %w", installationID, page, err)
		}
		if page == 1 {
			want = total
		} else if total != want {
			return nil, fmt.Errorf("%w: installation %d: total_count changed from %d to %d between pages",
				ErrIncomplete, installationID, want, total)
		}
		for _, r := range repos {
			if !seen[r.ID] {
				seen[r.ID] = true
				out = append(out, r)
			}
		}
		if !res.next {
			break
		}
	}
	if len(out) != want {
		return nil, fmt.Errorf("%w: installation %d: collected %d repositories, total_count is %d",
			ErrIncomplete, installationID, len(out), want)
	}
	return out, nil
}

// repositoryPage fetches one page with the installation token. A 401 means
// the token was revoked or expired early: it is replaced once and the page
// retried once. The token in use afterwards is returned.
func (c *Client) repositoryPage(ctx context.Context, installationID int64, tok string, page int) (reply, string, error) {
	in := call{
		method: http.MethodGet, endpoint: epRepositories, path: epRepositories + pageQuery(page),
		bearer: tok, scope: ScopeInstallation(installationID),
	}
	res, err := c.do(ctx, in)
	if !isStatus(err, http.StatusUnauthorized) {
		return res, tok, err
	}
	if tok, err = c.RefreshToken(ctx, installationID, tok); err != nil {
		return reply{}, "", err
	}
	in.bearer = tok
	res, err = c.do(ctx, in)
	return res, tok, err
}
