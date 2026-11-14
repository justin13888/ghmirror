package server

import (
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/justin13888/ghmirror/internal/auth"
	"github.com/justin13888/ghmirror/internal/githttp"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/web"
)

// route is where a request goes and what it is called in logs, spans and
// metrics. The template is one of a fixed set; nothing from the request
// becomes a label.
type route struct {
	template string
	handler  http.Handler
	// streams is true for responses that may legitimately take long
	// (packs, bundles, raw files); they get no per-request deadline.
	streams bool
}

// classify picks the handler, in this order: the sign-in routes, the
// stylesheet, the git endpoints, then the pages. Only the first two and
// the fixed refusal of non-upload-pack git services are reachable without
// authentication, and none of those reads a repository.
func (s *Server) classify(r *http.Request) route {
	p := r.URL.Path
	switch p {
	case auth.LoginPath, auth.CallbackPath, auth.LogoutPath, auth.CredentialPath:
		return route{template: p, handler: s.authH}
	case web.StylesheetPath:
		return route{template: p, handler: s.static}
	}
	if g := githttp.Match(r); g.Kind != githttp.KindNone {
		if g.Kind == githttp.KindForbidden {
			// Refused before authentication: the answer is the same fixed
			// text for every path, and a client is not asked for a
			// password only to be told no.
			return route{template: g.Template(), handler: http.HandlerFunc(s.forbidden)}
		}
		return route{template: g.Template(), handler: s.gitH, streams: true}
	}
	page := web.Parse(p)
	return route{
		template: page.Template(), handler: s.pagesH,
		streams: page.Kind == web.KindRaw || page.Kind == web.KindBundle,
	}
}

func (s *Server) forbidden(w http.ResponseWriter, _ *http.Request) { s.git.Forbidden(w) }

// ServeHTTP routes one request and reports it: a span, a log line and the
// request metrics. Credentials, cookies and query strings are never
// reported.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rt := s.classify(r)
	ctx, info := obs.WithRequestInfo(r.Context())
	ctx, span := s.tracer.Start(ctx, "HTTP "+r.Method+" "+rt.template, trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.request.method", r.Method), attribute.String("http.route", rt.template)))
	defer span.End()

	rec := &recorder{ResponseWriter: w}
	web.SetSecurityHeaders(w.Header())
	if !rt.streams {
		// Not every ResponseWriter has deadlines (HTTP/2, tests); the
		// server-level header and idle timeouts still apply.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(start.Add(pageTimeout))
		_ = rc.SetWriteDeadline(start.Add(pageTimeout))
	}
	s.serve(rec, r.WithContext(ctx), rt)

	status := rec.code()
	elapsed := time.Since(start)
	span.SetAttributes(attribute.Int("http.response.status_code", status))
	if status >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, http.StatusText(status))
	}
	s.metrics.HTTPRequests.WithLabelValues(rt.template, strconv.Itoa(status)).Inc()
	s.metrics.HTTPDuration.WithLabelValues(rt.template).Observe(elapsed.Seconds())
	s.log.InfoContext(ctx, "http request",
		"method", r.Method, "route", rt.template, "status", status,
		"duration_ms", elapsed.Milliseconds(), "bytes", rec.bytes, "subject", info.Subject())
}

// serve runs the handler and turns a panic into a 500, so one broken page
// is logged with its route and counted like any other request. The value
// panicked with is not logged: it could be anything, a secret included.
func (s *Server) serve(rec *recorder, r *http.Request, rt route) {
	ctx := r.Context()
	defer func() {
		if recover() == nil {
			return
		}
		s.log.ErrorContext(ctx, "http handler panicked", "route", rt.template)
		if !rec.wrote {
			http.Error(rec, "internal error", http.StatusInternalServerError)
		}
	}()
	rt.handler.ServeHTTP(rec, r)
}

// recorder notes the status and size of a response. Unwrap keeps
// http.ResponseController working through it (flushing, deadlines, full
// duplex), which the git and download handlers rely on.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(p []byte) (int, error) {
	if !r.wrote {
		r.status, r.wrote = http.StatusOK, true
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

// code is the status sent; a handler that wrote nothing sent 200.
func (r *recorder) code() int {
	if !r.wrote {
		return http.StatusOK
	}
	return r.status
}
