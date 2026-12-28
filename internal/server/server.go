// Package server composes the public HTTP interface (docs/spec.md section
// 7) from its parts: sign-in and clone credentials (auth), the HTML browser
// (web) and smart-HTTP clone and fetch (githttp). It owns the routing
// between them, the rule that everything but the sign-in routes and the
// stylesheet needs authentication, and what is logged, traced and counted
// per request.
package server

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/auth"
	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/githttp"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/web"
)

// Options configures the public interface. PublicURL, the OIDC issuer, client
// ID and its secret or key, SessionKey, State, Mirror and Git are required: there is no
// way to build a server that serves without authentication.
type Options struct {
	// PublicURL is the external base URL (GHM_PUBLIC_URL).
	PublicURL string
	// OIDCIssuer and OIDCClientID identify the identity provider and this
	// service to it, and exactly one of OIDCClientSecret and OIDCClientKey
	// proves it. The key is for providers that enforce FAPI 2.0.
	OIDCIssuer       string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCClientKey    *auth.ClientKey
	// OIDCMachineAudience is the audience of the issuer's access tokens that
	// work as a git password; empty when none does.
	OIDCMachineAudience string
	// SessionKey signs sessions and clone credentials
	// (datadir.Layout.SessionKey).
	SessionKey []byte
	State      *state.Store
	Mirror     *mirror.Store
	// Git runs upload-pack for clone and fetch.
	Git *gitx.Runner
	// LFS finds LFS objects for clients; nil when LFS is off.
	LFS *lfs.Reader
	// Archive holds the issues, pull requests and releases; nil shows none.
	Archive *archive.Dir
	// Status feeds the sync status page; nil in a process that does not
	// sync.
	Status web.StatusSource
	// MaxConcurrentGit overrides githttp.DefaultMaxConcurrent.
	MaxConcurrentGit int
	// TmpDir holds large upload-pack request bodies while they are
	// received (datadir.Layout.Tmp); the system's when empty.
	TmpDir string
	// OIDCHTTPClient talks to the identity provider; a default with a
	// timeout when nil.
	OIDCHTTPClient *http.Client
	Clock          clock.Clock
	Logger         *slog.Logger
	Metrics        *obs.Metrics
	Tracer         trace.Tracer
}

// Server is the handler of the public port.
type Server struct {
	auth   *auth.Auth
	authH  http.Handler
	static http.Handler
	git    *githttp.Handler
	pages  http.Handler
	// access is the route table (Routes) by template.
	access  map[string]Access
	log     *slog.Logger
	metrics *obs.Metrics
	tracer  trace.Tracer
}

// New builds the public interface. It does not contact the identity
// provider; call Auth().Discover to check it at startup.
func New(opts Options) (*Server, error) {
	if opts.State == nil || opts.Mirror == nil || opts.Git == nil {
		return nil, errors.New("server: State, Mirror and Git are required")
	}
	s := &Server{log: opts.Logger, metrics: opts.Metrics, tracer: opts.Tracer, static: web.Static()}
	if s.log == nil {
		s.log = obs.Discard()
	}
	if s.metrics == nil {
		s.metrics = obs.NewMetrics()
	}
	if s.tracer == nil {
		s.tracer = noop.NewTracerProvider().Tracer(obs.TracerName)
	}
	var err error
	s.auth, err = auth.New(auth.Options{
		PublicURL: opts.PublicURL, Issuer: opts.OIDCIssuer, ClientID: opts.OIDCClientID,
		ClientSecret: opts.OIDCClientSecret, ClientKey: opts.OIDCClientKey, MachineAudience: opts.OIDCMachineAudience,
		Key: opts.SessionKey, Clock: opts.Clock, Logger: s.log, Metrics: s.metrics, HTTPClient: opts.OIDCHTTPClient,
	})
	if err != nil {
		return nil, err
	}
	s.authH = s.auth.Handler()
	s.git, err = githttp.New(githttp.Options{
		State: opts.State, Mirror: opts.Mirror, Git: opts.Git, TmpDir: opts.TmpDir,
		LFS: opts.LFS, PublicURL: opts.PublicURL,
		MaxConcurrent: opts.MaxConcurrentGit, Logger: s.log, Metrics: s.metrics,
	})
	if err != nil {
		return nil, err
	}
	s.pages, err = web.New(web.Options{
		PublicURL: opts.PublicURL, State: opts.State, Mirror: opts.Mirror, Status: opts.Status, LFS: opts.LFS != nil,
		Archive: opts.Archive, Viewer: viewer, Clock: opts.Clock, Logger: s.log, Metrics: s.metrics,
	})
	if err != nil {
		return nil, err
	}
	s.access = map[string]Access{}
	for _, info := range Routes() {
		s.access[info.Template] = info.Access
	}
	return s, nil
}

// Auth returns the authenticator, for checking OIDC discovery at startup.
func (s *Server) Auth() *auth.Auth { return s.auth }

// viewer tells the pages who is signed in.
func viewer(r *http.Request) (web.Viewer, bool) {
	id, ok := auth.IdentityFrom(r.Context())
	if !ok {
		return web.Viewer{}, false
	}
	name := id.Name
	if name == "" {
		name = id.Subject
	}
	return web.Viewer{Name: name, LogoutToken: id.LogoutToken}, true
}

// Timeouts of the public listener. There is no overall read or write
// timeout on the server: a clone legitimately streams for a long time.
// Short requests get deadlines per request instead (see route).
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
	maxHeaderBytes    = 64 << 10
	// pageTimeout bounds reading and answering a request that does not
	// stream.
	pageTimeout = 2 * time.Minute
)

// NewHTTPServer returns an http.Server for the public port with the
// timeouts and limits this handler expects. The caller listens and shuts
// down.
func NewHTTPServer(addr string, handler http.Handler, logger *slog.Logger) *http.Server {
	if logger == nil {
		logger = obs.Discard()
	}
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		// Without this net/http answers "OPTIONS *" itself, around the
		// handler and so without its headers, logging and metrics.
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}
