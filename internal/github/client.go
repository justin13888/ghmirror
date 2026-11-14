// Package github is the minimal GitHub App client ghmirror needs: the App
// JWT, installation tokens, the installation and repository listings, and
// the rate-limit pause (docs/spec.md section 3). It is built on net/http;
// no token ever reaches a log line, an error, a span or a metric label.
package github

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/obs"
)

const (
	// DefaultTimeout bounds one API call when Options.HTTP is nil.
	DefaultTimeout = 30 * time.Second
	// maxBody caps a response body; a page of 100 repositories is far
	// smaller.
	maxBody = 32 << 20
	// gitUsername is the HTTP Basic username GitHub expects with an
	// installation token.
	gitUsername = "x-access-token"

	epInstallations = "/app/installations"
	epAccessTokens  = "/app/installations/{id}/access_tokens" //nolint:gosec // G101: an endpoint template, not a credential
	epRepositories  = "/installation/repositories"
)

// ErrIncomplete marks a listing whose pages do not add up to what GitHub
// said there is. Such a listing is never returned as data.
var ErrIncomplete = errors.New("github: listing is incomplete")

// APIError is a response with a status the client does not accept.
type APIError struct {
	// Endpoint is the endpoint template, never a full URL.
	Endpoint string
	Status   int
	// Message is GitHub's own explanation, bounded.
	Message string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("github: %s: HTTP %d", e.Endpoint, e.Status)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

// Options configures a Client. AppID, Key, APIURL and GitURL are required.
type Options struct {
	AppID int64
	// Key signs the App JWT; see LoadKey.
	Key *rsa.PrivateKey
	// APIURL and GitURL are config.GitHubAPIURL and config.GitHubURL.
	APIURL string
	GitURL string
	// HTTP performs the requests; a client with DefaultTimeout when nil.
	HTTP    *http.Client
	Clock   clock.Clock
	Logger  *slog.Logger
	Metrics *obs.Metrics
	Tracer  trace.Tracer
}

// Client talks to the GitHub API as one App. It is safe for concurrent use.
type Client struct {
	appID   int64
	key     *rsa.PrivateKey
	api     string
	git     string
	http    *http.Client
	clock   clock.Clock
	log     *slog.Logger
	metrics *obs.Metrics
	tracer  trace.Tracer
	limiter limiter

	tokMu  sync.Mutex
	tokens map[int64]*tokenEntry
}

// New validates the options and returns a Client.
func New(opts Options) (*Client, error) {
	if opts.AppID <= 0 || opts.Key == nil {
		return nil, errors.New("github: Options.AppID and Options.Key are required")
	}
	if gitx.Origin(opts.APIURL) == "" || gitx.Origin(opts.GitURL) == "" {
		return nil, errors.New("github: Options.APIURL and Options.GitURL must be http(s) URLs")
	}
	c := &Client{
		appID:   opts.AppID,
		key:     opts.Key,
		api:     strings.TrimRight(opts.APIURL, "/"),
		git:     strings.TrimRight(opts.GitURL, "/"),
		http:    opts.HTTP,
		clock:   opts.Clock,
		log:     opts.Logger,
		metrics: opts.Metrics,
		tracer:  opts.Tracer,
		tokens:  map[int64]*tokenEntry{},
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: DefaultTimeout}
	}
	if c.clock == nil {
		c.clock = clock.System{}
	}
	if c.log == nil {
		c.log = obs.Discard()
	}
	if c.metrics == nil {
		c.metrics = obs.NewMetrics()
	}
	if c.tracer == nil {
		c.tracer = noop.NewTracerProvider().Tracer(obs.TracerName)
	}
	return c, nil
}

// RemoteURL is the git remote of a repository: <GitURL>/<owner>/<repo>.git,
// without credentials.
func (c *Client) RemoteURL(fullName string) string {
	return c.git + "/" + fullName + ".git"
}

// PausedUntil returns when the global rate-limit pause ends, or the zero
// time when the client is not paused. While paused every call fails with a
// *RateLimitError without sending anything; the scheduler holds its syncs
// back as well.
func (c *Client) PausedUntil() time.Time {
	return c.limiter.pausedUntil(c.clock.Now())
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
}

// do sends one request and returns the body of a 2xx response. A 403 or 429
// starts the global pause and comes back as *RateLimitError; any other
// status as *APIError.
func (c *Client) do(ctx context.Context, in call) ([]byte, error) {
	if until := c.PausedUntil(); !until.IsZero() {
		return nil, &RateLimitError{Until: until}
	}
	ctx, span := c.tracer.Start(ctx, "github "+in.method+" "+in.endpoint, trace.WithAttributes(
		attribute.String("github.endpoint", in.endpoint)))
	defer span.End()
	start := time.Now()
	status, body, err := c.roundTrip(ctx, in)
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
		return nil, err
	}
	c.log.DebugContext(ctx, "github api call", "endpoint", in.endpoint, "status", label)
	return body, nil
}

func (c *Client) roundTrip(ctx context.Context, in call) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, in.method, c.api+in.path, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("github: %s: build request: %w", in.endpoint, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ghmirror")
	req.Header.Set("Authorization", "Bearer "+in.bearer)
	resp, err := c.http.Do(req)
	if err != nil {
		// The error names the URL, which holds no secret; the token is in a
		// header and net/http never prints headers.
		return 0, nil, fmt.Errorf("github: %s: %w", in.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("github: %s: read response: %w", in.endpoint, err)
	}
	if len(body) > maxBody {
		return resp.StatusCode, nil, fmt.Errorf("github: %s: response exceeds %d bytes", in.endpoint, maxBody)
	}
	if left, err := strconv.ParseFloat(resp.Header.Get("X-RateLimit-Remaining"), 64); err == nil {
		c.metrics.GitHubRateLimitRemaining.Set(left)
	}
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		until := c.limiter.limited(resp.Header, c.clock.Now())
		c.log.WarnContext(ctx, "github rate limit: pausing", "endpoint", in.endpoint,
			"status", resp.StatusCode, "until", until.UTC().Format(time.RFC3339))
		return resp.StatusCode, nil, &RateLimitError{Until: until}
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return resp.StatusCode, nil, &APIError{Endpoint: in.endpoint, Status: resp.StatusCode, Message: errorMessage(body)}
	}
	c.limiter.ok()
	return resp.StatusCode, body, nil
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

// appCall sends a request authenticated as the App.
func (c *Client) appCall(ctx context.Context, method, endpoint, path string) ([]byte, error) {
	jwt, err := signJWT(c.key, c.appID, c.clock.Now())
	if err != nil {
		return nil, err
	}
	return c.do(ctx, call{method: method, endpoint: endpoint, path: path, bearer: jwt})
}
