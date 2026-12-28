// Package github is the minimal GitHub App client ghmirror needs: the App
// JWT, installation tokens, the installation and repository listings, issues,
// pull requests and releases (docs/spec/13-archive.md), and
// the rate-limit pause (docs/spec/03-sync.md). It is built on net/http;
// no token ever reaches a log line, an error, a span or a metric label.
package github

import (
	"crypto/rsa"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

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
	epApp           = "/app"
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
	appID int64
	key   *rsa.PrivateKey
	api   string
	git   string
	http  *http.Client
	// direct is http, except that it does not follow redirects.
	direct  *http.Client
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
	direct := *c.http
	direct.CheckRedirect = keepRedirect
	c.direct = &direct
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
