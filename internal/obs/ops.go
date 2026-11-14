package obs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Paths of the ops interface (docs/spec.md section 8). Nothing else is
// served on the ops port.
const (
	HealthPath  = "/healthz"
	ReadyPath   = "/readyz"
	MetricsPath = "/metrics"
)

// opsShutdownTimeout bounds the drain of in-flight probe and scrape requests
// once the server is told to stop.
const opsShutdownTimeout = 5 * time.Second

// OpsOptions configures an OpsServer.
type OpsOptions struct {
	// Addr is the listen address (GHM_OPS_ADDR).
	Addr string
	// Metrics is the registry /metrics serves, next to the Go runtime and
	// process collectors.
	Metrics *Metrics
	// Readiness is what /readyz evaluates; an empty set when nil.
	Readiness *Readiness
	Logger    *slog.Logger
}

// OpsServer serves /healthz, /readyz and /metrics, unauthenticated, on its
// own listener: it must never be reachable from where users are.
type OpsServer struct {
	addr      string
	log       *slog.Logger
	readiness *Readiness
	handler   http.Handler

	mu sync.Mutex
	ln net.Listener
}

// NewOpsServer builds the server without opening the listener.
func NewOpsServer(opts OpsOptions) *OpsServer {
	s := &OpsServer{addr: opts.Addr, log: opts.Logger, readiness: opts.Readiness}
	if s.log == nil {
		s.log = Discard()
	}
	if s.readiness == nil {
		s.readiness = NewReadiness()
	}
	// The runtime collectors live on their own registry: the ghmirror
	// registry holds exactly the documented ghmirror_* metrics.
	runtime := prometheus.NewRegistry()
	runtime.MustRegister(collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	gatherers := prometheus.Gatherers{runtime}
	if opts.Metrics != nil {
		gatherers = append(gatherers, opts.Metrics.Registry())
	}
	metrics := promhttp.HandlerFor(gatherers, promhttp.HandlerOpts{
		ErrorLog:      slog.NewLogLogger(s.log.Handler(), slog.LevelError),
		ErrorHandling: promhttp.ContinueOnError,
	})

	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Exact paths only: no prefix matching, no redirects, nothing a
		// future handler could be mounted under by accident.
		var h http.Handler
		switch r.URL.Path {
		case HealthPath:
			h = http.HandlerFunc(s.health)
		case ReadyPath:
			h = http.HandlerFunc(s.ready)
		case MetricsPath:
			h = metrics
		default:
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		h.ServeHTTP(w, r)
	})
	return s
}

// Handler returns the ops routes, for tests and for embedding.
func (s *OpsServer) Handler() http.Handler { return s.handler }

func (s *OpsServer) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

// readyBody is the JSON /readyz answers with.
type readyBody struct {
	Status string        `json:"status"`
	Checks []CheckResult `json:"checks"`
}

func (s *OpsServer) ready(w http.ResponseWriter, r *http.Request) {
	results, ok := s.readiness.Check(r.Context())
	body := readyBody{Status: "ready", Checks: results}
	code := http.StatusOK
	if !ok {
		body.Status, code = "unavailable", http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		s.log.DebugContext(r.Context(), "write readiness response", "error", err)
	}
}

// Listen opens the listener. After it returns nil the port accepts
// connections and Addr reports the bound address; Serve must follow.
func (s *OpsServer) Listen(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("obs: ops server: listen on %s: %w", s.addr, err)
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	s.log.InfoContext(ctx, "ops server listening", "addr", ln.Addr().String())
	return nil
}

// Addr returns the bound address, or "" before Listen.
func (s *OpsServer) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Serve answers requests until ctx is cancelled, then drains in-flight
// requests for a bounded time and returns nil. It opens the listener itself
// when Listen was not called. Any other reason to stop is an error.
func (s *OpsServer) Serve(ctx context.Context) error {
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		if err := s.Listen(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		ln = s.ln
		s.mu.Unlock()
	}
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// A scrape of a large registry over a slow link fits; a stuck
		// client does not hold a connection for ever.
		WriteTimeout:   30 * time.Second,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 16 << 10,
		ErrorLog:       slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()

	select {
	case err := <-failed:
		return fmt.Errorf("obs: ops server: %w", err)
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), opsShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(drain); err != nil {
		_ = srv.Close()
		return fmt.Errorf("obs: ops server: shutdown: %w", err)
	}
	if err := <-failed; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("obs: ops server: %w", err)
	}
	s.log.InfoContext(ctx, "ops server stopped")
	return nil
}
