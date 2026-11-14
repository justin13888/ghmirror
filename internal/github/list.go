package github

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
)

const (
	// perPage is the page size, GitHub's maximum.
	perPage = 100
	// maxInstallationPages bounds the installation listing against a
	// server that never returns a short page.
	maxInstallationPages = 1000
)

func pageQuery(page int) string {
	return "?per_page=" + strconv.Itoa(perPage) + "&page=" + strconv.Itoa(page)
}

// Installations lists every installation of the App. An error means the
// listing is unusable; a nil error means every page arrived.
func (c *Client) Installations(ctx context.Context) ([]Installation, error) {
	seen := map[int64]bool{}
	var out []Installation
	for page := 1; ; page++ {
		if page > maxInstallationPages {
			return nil, fmt.Errorf("%w: more than %d pages of installations", ErrIncomplete, maxInstallationPages)
		}
		body, err := c.appCall(ctx, http.MethodGet, epInstallations, epInstallations+pageQuery(page))
		if err != nil {
			return nil, fmt.Errorf("list installations (page %d): %w", page, err)
		}
		items, err := decodeInstallations(body)
		if err != nil {
			return nil, fmt.Errorf("github: page %d: %w", page, err)
		}
		for _, inst := range items {
			if !seen[inst.ID] {
				seen[inst.ID] = true
				out = append(out, inst)
			}
		}
		if len(items) < perPage {
			return out, nil
		}
	}
}

// Repositories lists every repository the installation can read. The
// listing is complete or it is an error: every page must return 200, every
// page must report the same total_count, and the number of distinct
// repository IDs collected must equal it. Anything else is ErrIncomplete
// (or the request's own error), never a short or empty slice.
func (c *Client) Repositories(ctx context.Context, installationID int64) ([]Repository, error) {
	tok, err := c.Token(ctx, installationID)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var out []Repository
	want := 0
	for page := 1; ; page++ {
		var body []byte
		if body, tok, err = c.repositoryPage(ctx, installationID, tok, page); err != nil {
			return nil, fmt.Errorf("list repositories of installation %d (page %d): %w", installationID, page, err)
		}
		total, repos, err := decodeRepositories(body)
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
		// Stop when everything is here, when a page brought nothing, or
		// after the last page total_count allows for.
		if len(out) >= want || len(repos) == 0 || page > want/perPage {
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
func (c *Client) repositoryPage(ctx context.Context, installationID int64, tok string, page int) ([]byte, string, error) {
	in := call{method: http.MethodGet, endpoint: epRepositories, path: epRepositories + pageQuery(page), bearer: tok}
	body, err := c.do(ctx, in)
	if !isStatus(err, http.StatusUnauthorized) {
		return body, tok, err
	}
	if tok, err = c.RefreshToken(ctx, installationID, tok); err != nil {
		return nil, "", err
	}
	in.bearer = tok
	body, err = c.do(ctx, in)
	return body, tok, err
}
