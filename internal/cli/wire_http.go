//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/justin13888/ghmirror/internal/auth"
	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/sched"
	"github.com/justin13888/ghmirror/internal/server"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/web"
)

// PublicService is the name of the public HTTP server among the services.
const PublicService = "http server"

// publicDrainTimeout is how long in-flight requests get to finish at
// shutdown before their connections are closed. It fits inside the
// supervisor's own deadline; a clone that is still streaming then is cut,
// and git reports a short read.
const publicDrainTimeout = 10 * time.Second

// wirePublic adds the public HTTP server: sign-in, the browser and clone
// over HTTP. It runs in every mode; a read-only process serves what the
// writer mirrored. scheduler is nil in such a process.
func wirePublic(c *Components, scheduler *sched.Scheduler) error {
	cfg := c.Config
	key, err := c.Layout.SessionKey()
	if err != nil {
		return err
	}
	secret, err := clientSecret(cfg)
	if err != nil {
		return err
	}
	opts := server.Options{
		PublicURL: cfg.PublicURL, OIDCIssuer: cfg.OIDCIssuer, OIDCClientID: cfg.OIDCClientID, OIDCClientSecret: secret,
		SessionKey: key, State: c.State, Mirror: c.Mirrors, Git: c.Git, TmpDir: c.Layout.Tmp,
		Clock: c.Clock, Logger: c.Logger, Metrics: c.Metrics, Tracer: c.Tracing.Tracer(),
	}
	if scheduler != nil {
		// Assigned only when there is one: a nil *sched.Scheduler inside
		// the interface would not be a nil interface.
		opts.Status = &schedulerStatus{scheduler: scheduler, state: c.State}
	}
	handler, err := server.New(opts)
	if err != nil {
		return err
	}
	p := &publicServer{addr: cfg.HTTPAddr, handler: handler, log: c.Logger.With("service", PublicService)}
	c.Add(Service{Name: PublicService, Start: p.Listen, Run: p.Serve})
	c.Readiness.Register(PublicListenerReadyCheck, p.Ready)
	return nil
}

// clientSecret reads the OIDC client secret; "" for a public PKCE client.
func clientSecret(cfg *config.Config) (string, error) {
	if cfg.OIDCClientSecretFile == "" {
		return "", nil
	}
	return auth.ReadSecretFile(cfg.OIDCClientSecretFile)
}

// schedulerStatus adapts the scheduler to the status page.
type schedulerStatus struct {
	scheduler *sched.Scheduler
	state     *state.Store
}

// SyncStatus reports the scheduler's view and the failing repositories.
func (s *schedulerStatus) SyncStatus(ctx context.Context) (web.SyncStatus, error) {
	st, err := s.scheduler.Status(ctx)
	if err != nil {
		return web.SyncStatus{}, err
	}
	failing, err := s.state.ListRepos(ctx, state.ListFilter{Statuses: []state.Status{state.StatusFailing}})
	if err != nil {
		return web.SyncStatus{}, err
	}
	reason := st.PausedReason
	if reason != "" && !st.PausedUntil.IsZero() {
		reason += " (until " + st.PausedUntil.UTC().Format("15:04:05 UTC") + ")"
	}
	if reason == "" && st.DiscoveryError != "" {
		// Not paused, but not discovering either: known repositories keep
		// syncing and nothing new is found. Worth a line on the page.
		reason = "discovery incomplete: " + st.DiscoveryError
	}
	return web.SyncStatus{LastCycle: st.LastCycleAt, PausedReason: reason, Counts: st.Counts, Failing: failing}, nil
}

// publicServer is the listener of the public port and its lifecycle.
type publicServer struct {
	addr    string
	handler http.Handler
	log     *slog.Logger

	mu sync.Mutex
	ln net.Listener
}

// Listen binds the public port, so readiness and later services can count
// on it.
func (p *publicServer) Listen(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", p.addr)
	if err != nil {
		return fmt.Errorf("http server: listen on %s: %w", p.addr, err)
	}
	p.mu.Lock()
	p.ln = ln
	p.mu.Unlock()
	p.log.InfoContext(ctx, "http server listening", "addr", ln.Addr().String())
	return nil
}

func (p *publicServer) listener() net.Listener {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ln
}

// Serve answers requests until ctx ends, then stops accepting, gives
// in-flight requests publicDrainTimeout and closes what is left.
func (p *publicServer) Serve(ctx context.Context) error {
	ln := p.listener()
	if ln == nil {
		return errors.New("http server: not listening")
	}
	srv := server.NewHTTPServer(p.addr, p.handler, p.log)
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), publicDrainTimeout)
	defer cancel()
	if err := srv.Shutdown(drain); err != nil {
		// Long transfers do not finish in a drain; cutting them is the
		// expected way out, not a failure of the shutdown.
		p.log.InfoContext(ctx, "http server: closing connections still open after the drain", "error", err.Error())
		_ = srv.Close()
	}
	if err := <-failed; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	p.log.InfoContext(ctx, "http server stopped")
	return nil
}

// Ready is the public_listener readiness check: the port accepts a
// connection.
func (p *publicServer) Ready(ctx context.Context) error {
	ln := p.listener()
	if ln == nil {
		return errors.New("not listening")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		return fmt.Errorf("public port does not accept connections: %w", err)
	}
	return conn.Close()
}

// checkOIDC runs discovery against the configured issuer, as the first
// sign-in would, and reports the endpoints it found.
func checkOIDC(ctx context.Context, cc *CheckContext) (string, error) {
	cfg, err := cc.NeedConfig()
	if err != nil {
		return "", err
	}
	if _, err := clientSecret(cfg); err != nil {
		return "", err
	}
	doc, err := auth.DiscoverIssuer(ctx, cfg.OIDCIssuer, nil)
	if err != nil {
		return "", err
	}
	cc.Listf("authorization endpoint  %s", doc.AuthorizationEndpoint)
	cc.Listf("token endpoint          %s", doc.TokenEndpoint)
	cc.Listf("redirect URI to register  %s", strings.TrimSuffix(cfg.PublicURL, "/")+auth.CallbackPath)
	client := "public client (PKCE, no secret)"
	if cfg.OIDCClientSecretFile != "" {
		client = "confidential client (secret file readable)"
	}
	return fmt.Sprintf("issuer %s answers discovery; client %s, %s", cfg.OIDCIssuer, cfg.OIDCClientID, client), nil
}
