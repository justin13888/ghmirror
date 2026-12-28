package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// PausedUntil returns when the global rate-limit pause ends, or the zero
// time when there is none. While it lasts every call fails with a
// *RateLimitError without sending anything, and the scheduler holds its
// fetches back as well. A primary limit of one credential is not global:
// only calls with that credential fail, with a scoped *RateLimitError.
func (c *Client) PausedUntil() time.Time {
	until, _ := c.limiter.pausedUntil(c.clock.Now(), ScopeGlobal)
	return until
}

// call is one API request.
type call struct {
	method string
	// endpoint is the template used for metrics, spans and errors.
	endpoint string
	// path is the real path and query below the API URL.
	path string
	// bearer is the App JWT or an installation token.
	bearer string
	// scope is the rate-limit scope of the credential.
	scope string
	// direct returns a redirect as an error instead of following it.
	direct bool
}

// reply is a 2xx response.
type reply struct {
	body []byte
	// next is true when the Link header names a next page.
	next bool
	// nextQuery is the query of that page.
	nextQuery string
}

// do sends one request and returns the 2xx response. A rate limit (see
// classify) starts a pause and comes back as *RateLimitError; any other
// status as *APIError, which pauses nothing.
func (c *Client) do(ctx context.Context, in call) (reply, error) {
	if until, scope := c.limiter.pausedUntil(c.clock.Now(), in.scope); !until.IsZero() {
		return reply{}, &RateLimitError{Until: until, Scope: scope}
	}
	ctx, span := c.tracer.Start(ctx, "github "+in.method+" "+in.endpoint, trace.WithAttributes(
		attribute.String("github.endpoint", in.endpoint)))
	defer span.End()
	start := time.Now()
	status, out, err := c.roundTrip(ctx, in)
	label := "error"
	if status != 0 {
		label = strconv.Itoa(status)
		span.SetAttributes(attribute.Int("http.status_code", status))
	}
	c.metrics.GitHubRequests.WithLabelValues(in.endpoint, label).Inc()
	c.metrics.GitHubRequestDuration.WithLabelValues(in.endpoint).Observe(time.Since(start).Seconds())
	if err != nil {
		span.SetStatus(codes.Error, "request failed")
		c.log.DebugContext(ctx, "github api call", "endpoint", in.endpoint, "status", label, "error", err.Error())
		return reply{}, err
	}
	c.log.DebugContext(ctx, "github api call", "endpoint", in.endpoint, "status", label)
	return out, nil
}

func (c *Client) roundTrip(ctx context.Context, in call) (int, reply, error) {
	req, err := http.NewRequestWithContext(ctx, in.method, c.api+in.path, nil)
	if err != nil {
		return 0, reply{}, fmt.Errorf("github: %s: build request: %w", in.endpoint, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ghmirror")
	req.Header.Set("Authorization", "Bearer "+in.bearer)
	client := c.http
	if in.direct {
		client = c.direct
	}
	resp, err := client.Do(req)
	if err != nil {
		// The error names the URL, which holds no secret; the token is in a
		// header and net/http never prints headers.
		return 0, reply{}, fmt.Errorf("github: %s: %w", in.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return resp.StatusCode, reply{}, fmt.Errorf("github: %s: read response: %w", in.endpoint, err)
	}
	if len(body) > maxBody {
		return resp.StatusCode, reply{}, fmt.Errorf("github: %s: response exceeds %d bytes", in.endpoint, maxBody)
	}
	c.noteQuota(in.scope, resp.Header)
	if lim, limited := classify(resp.StatusCode, resp.Header, body); limited {
		rl := c.limiter.limited(in.endpoint, in.scope, lim, resp.Header, c.clock.Now())
		c.log.WarnContext(ctx, "github rate limit: pausing", "endpoint", in.endpoint, "status", resp.StatusCode,
			"scope", rl.Scope, "until", rl.Until.UTC().Format(time.RFC3339))
		return resp.StatusCode, reply{}, rl
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, reply{}, &APIError{Endpoint: in.endpoint, Status: resp.StatusCode, Message: errorMessage(body)}
	}
	c.limiter.ok(in.endpoint)
	return resp.StatusCode, reply{body: body, next: hasNext(resp.Header), nextQuery: nextQuery(resp.Header)}, nil
}

// noteQuota remembers the quota a response of the API reports.
func (c *Client) noteQuota(scope string, h http.Header) {
	if left, err := strconv.ParseFloat(h.Get("X-RateLimit-Remaining"), 64); err == nil {
		c.metrics.GitHubRateLimitRemaining.Set(left)
	}
	c.limiter.note(scope, h)
}

// hasNext reports whether a Link header names a next page. The end of a
// listing is the page without one, never a page that merely looks short.
func hasNext(h http.Header) bool {
	for _, v := range h.Values("Link") {
		for part := range strings.SplitSeq(v, ",") {
			if strings.Contains(part, `rel="next"`) {
				return true
			}
		}
	}
	return false
}

// errorMessage extracts GitHub's "message" from an error body, bounded and
// on one line.
func errorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		return ""
	}
	msg := strings.Join(strings.Fields(e.Message), " ")
	if len(msg) > 200 {
		msg = strings.ToValidUTF8(msg[:200], "") + "..."
	}
	return msg
}

// isStatus reports whether err is an *APIError with the status.
func isStatus(err error, status int) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == status
}

// installationCall sends a request with the installation token in.bearer. A
// 401 means the token was revoked or expired early: it is replaced once and
// the request retried once. The token in use afterwards is returned.
func (c *Client) installationCall(ctx context.Context, installationID int64, in call) (reply, string, error) {
	in.scope = ScopeInstallation(installationID)
	res, err := c.do(ctx, in)
	if !isStatus(err, http.StatusUnauthorized) {
		return res, in.bearer, err
	}
	if in.bearer, err = c.RefreshToken(ctx, installationID, in.bearer); err != nil {
		return reply{}, "", err
	}
	res, err = c.do(ctx, in)
	return res, in.bearer, err
}

// appCall sends a request authenticated as the App.
func (c *Client) appCall(ctx context.Context, method, endpoint, path string) (reply, error) {
	jwt, err := signJWT(c.key, c.appID, c.clock.Now())
	if err != nil {
		return reply{}, err
	}
	return c.do(ctx, call{method: method, endpoint: endpoint, path: path, bearer: jwt, scope: ScopeApp})
}
