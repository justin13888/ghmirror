package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	// assetStall ends a download that makes no progress for so long. There is
	// no limit on the whole of it.
	assetStall = 2 * time.Minute
	// maxAssetRedirects is how often a download may be sent on.
	maxAssetRedirects = 3
)

// Asset opens the content of a release asset, or returns ErrGone. The API
// sends the client on to a storage host with a signed URL: the token does not
// go there, and the URL goes into no error.
func (c *Client) Asset(ctx context.Context, r RepoRef, id int64) (io.ReadCloser, error) {
	target, err := repoPath(r, epAsset, id)
	if err != nil {
		return nil, err
	}
	if err := c.spare(r); err != nil {
		return nil, err
	}
	scope := ScopeInstallation(r.Installation)
	if until, which := c.limiter.pausedUntil(c.clock.Now(), scope); !until.IsZero() {
		return nil, &RateLimitError{Until: until, Scope: which}
	}
	tok, err := c.Token(ctx, r.Installation)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	body := &assetBody{ctx: ctx, cancel: cancel}
	body.timer = time.AfterFunc(assetStall, func() { cancel(errAssetStalled) })
	resp, stored, err := c.openAsset(ctx, c.api+target, tok, scope)
	if err == nil && !stored && resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		if tok, err = c.RefreshToken(ctx, r.Installation, tok); err == nil {
			resp, stored, err = c.openAsset(ctx, c.api+target, tok, scope)
		}
	}
	if err == nil {
		if err = c.assetStatus(resp, stored, scope); err != nil {
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		body.timer.Stop()
		cancel(nil)
		return nil, err
	}
	body.ReadCloser = resp.Body
	return body, nil
}

// openAsset asks the API and goes where it points to, without the token.
// stored tells the answer of the storage host from one of the API, which alone
// says something about the token and the quota.
func (c *Client) openAsset(ctx context.Context, target, tok, scope string) (resp *http.Response, stored bool, err error) {
	client := &http.Client{Transport: c.http.Transport, CheckRedirect: keepRedirect}
	from, err := url.Parse(target)
	if err != nil {
		return nil, false, fmt.Errorf("github: %s: the URL does not parse", epAsset)
	}
	at := from
	for range maxAssetRedirects + 1 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, at.String(), nil)
		if err != nil {
			return nil, false, fmt.Errorf("github: %s: refused redirect", epAsset)
		}
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("User-Agent", "ghmirror")
		if at == from {
			req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		start := time.Now()
		resp, err := client.Do(req)
		if at == from {
			label := "error"
			if err == nil {
				label = strconv.Itoa(resp.StatusCode)
				c.noteQuota(scope, resp.Header)
				// Being sent on is GitHub's success, whatever storage says.
				if resp.StatusCode == http.StatusOK || resp.StatusCode/100 == 3 {
					c.limiter.ok(epAsset)
				}
			}
			c.metrics.GitHubRequests.WithLabelValues(epAsset, label).Inc()
			c.metrics.GitHubRequestDuration.WithLabelValues(epAsset).Observe(time.Since(start).Seconds())
		}
		if err != nil {
			var u *url.Error
			if errors.As(err, &u) {
				err = u.Err
			}
			return nil, false, fmt.Errorf("github: %s: %w", epAsset, err)
		}
		if resp.StatusCode < 300 || resp.StatusCode > 399 {
			return resp, at != from, nil
		}
		next, err := resp.Location()
		_ = resp.Body.Close()
		if err != nil || next.Host == "" || (next.Scheme != "https" && (next.Scheme != "http" || from.Scheme != "http")) {
			return nil, false, fmt.Errorf("github: %s: refused redirect", epAsset)
		}
		at = next
	}
	return nil, false, fmt.Errorf("github: %s: too many redirects", epAsset)
}

// assetStatus turns anything but the content into an error. A refusal of the
// storage host concerns this asset only: it is no rate limit of GitHub's.
func (c *Client) assetStatus(resp *http.Response, stored bool, scope string) error {
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if stored {
		return fmt.Errorf("github: %s: the storage host answered HTTP %d", epAsset, resp.StatusCode)
	}
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusGone:
		return fmt.Errorf("%w: %s: HTTP %d", ErrGone, epAsset, resp.StatusCode)
	}
	// A failure to read it leaves an error without GitHub's explanation.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if lim, limited := classify(resp.StatusCode, resp.Header, body); limited {
		return c.limiter.limited(epAsset, scope, lim, resp.Header, c.clock.Now())
	}
	return &APIError{Endpoint: epAsset, Status: resp.StatusCode, Message: errorMessage(body)}
}

// keepRedirect makes a client return a redirect instead of following it.
func keepRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var errAssetStalled = errors.New("the transfer stalled")

// assetBody is the content of an asset; see assetStall.
type assetBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
}

func (b *assetBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(assetStall)
	}
	if err != nil && !errors.Is(err, io.EOF) && errors.Is(context.Cause(b.ctx), errAssetStalled) {
		err = errAssetStalled
	}
	return n, err
}

func (b *assetBody) Close() error {
	b.timer.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}
