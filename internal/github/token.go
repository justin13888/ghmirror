package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

const (
	// refreshBefore is how long before its expiry a cached installation
	// token is replaced.
	refreshBefore = 10 * time.Minute
	// mintRetryAfter is how long a failed token request is remembered. Many
	// repositories wait for the same installation's token; when GitHub is
	// down they must not each spend a full timeout finding that out.
	mintRetryAfter = 30 * time.Second
)

// tokenEntry is the cached token of one installation. Its semaphore makes
// minting single-flight: whoever holds it mints, everyone else waits and
// then finds the fresh token.
type tokenEntry struct {
	sem     chan struct{}
	token   string
	expires time.Time
	// failed and failedAt remember the last failed mint.
	failed   error
	failedAt time.Time
}

func (c *Client) entry(installationID int64) *tokenEntry {
	c.tokMu.Lock()
	defer c.tokMu.Unlock()
	e, ok := c.tokens[installationID]
	if !ok {
		e = &tokenEntry{sem: make(chan struct{}, 1)}
		c.tokens[installationID] = e
	}
	return e
}

// Token returns an installation token valid for at least ten more minutes,
// minting one when the cache has none.
func (c *Client) Token(ctx context.Context, installationID int64) (string, error) {
	return c.token(ctx, installationID, "", false)
}

// RefreshToken replaces a token the server rejected. stale is the rejected
// token: when the cache already holds a different one (another caller got
// there first) that one is returned and nothing is minted.
func (c *Client) RefreshToken(ctx context.Context, installationID int64, stale string) (string, error) {
	return c.token(ctx, installationID, stale, true)
}

func (c *Client) token(ctx context.Context, installationID int64, stale string, force bool) (string, error) {
	if installationID <= 0 {
		return "", fmt.Errorf("github: invalid installation ID %d", installationID)
	}
	e := c.entry(installationID)
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("github: waiting for the token of installation %d: %w", installationID, ctx.Err())
	}
	defer func() { <-e.sem }()

	now := c.clock.Now()
	rejected := force && e.token == stale
	if e.token != "" && !rejected && now.Before(e.expires.Add(-refreshBefore)) {
		return e.token, nil
	}
	if e.failed != nil && now.Sub(e.failedAt) < mintRetryAfter && !now.Before(e.failedAt) {
		return "", e.failed
	}
	out, err := c.appCall(ctx, http.MethodPost, epAccessTokens,
		"/app/installations/"+strconv.FormatInt(installationID, 10)+"/access_tokens")
	if err == nil {
		e.token, e.expires, err = decodeToken(out.body)
	}
	if err != nil {
		e.token, e.expires = "", time.Time{}
		err = fmt.Errorf("github: token for installation %d: %w", installationID, err)
		// A rate limit is remembered by the pause itself, exactly as long
		// as it lasts.
		var limited *RateLimitError
		if ctx.Err() == nil && !errors.As(err, &limited) {
			e.failed, e.failedAt = err, now
		}
		return "", err
	}
	e.failed = nil
	return e.token, nil
}

// Credentials returns what git needs to fetch from the installation's
// repositories: the token as the password of x-access-token, bound to the
// origin of the git URL.
func (c *Client) Credentials(ctx context.Context, installationID int64) (*gitx.Credentials, error) {
	tok, err := c.Token(ctx, installationID)
	if err != nil {
		return nil, err
	}
	return c.credentials(tok), nil
}

// RefreshCredentials is Credentials after git reported an authentication
// failure with the stale ones.
func (c *Client) RefreshCredentials(ctx context.Context, installationID int64, stale *gitx.Credentials) (*gitx.Credentials, error) {
	old := ""
	if stale != nil {
		old = stale.Password
	}
	tok, err := c.RefreshToken(ctx, installationID, old)
	if err != nil {
		return nil, err
	}
	return c.credentials(tok), nil
}

func (c *Client) credentials(token string) *gitx.Credentials {
	return &gitx.Credentials{Username: gitUsername, Password: token, Origin: gitx.Origin(c.git)}
}
