package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

// A browser that opens a deep link is sent through the identity provider
// and lands on that link, signed in; signing out ends the session.
func TestSignInRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.idp.SetUser(fakeoidc.User{Subject: "user-42", Name: "Ada <Lovelace>"})
	b := e.browser()
	target := "/Acme/Widget/-/tree/main/src?x=1"
	p := b.get(target)
	if p.Status != http.StatusOK || p.URL.RequestURI() != target || !strings.Contains(p.Body, "main.go") {
		t.Fatalf("deep link ended at %s with %d", p.URL, p.Status)
	}
	if !strings.Contains(p.Body, "Ada &lt;Lovelace&gt;") {
		t.Error("the page does not show who is signed in")
	}
	if p.Header.Get("Content-Security-Policy") != specCSP {
		t.Errorf("CSP = %q", p.Header.Get("Content-Security-Policy"))
	}
	// The sign-in pages and the stylesheet are the only things served
	// without a session, and carry the same headers.
	anon := e.browser()
	for _, public := range []string{"/static/style.css", "/auth/credential"} {
		got := anon.get(public)
		if got.Header.Get("Content-Security-Policy") != specCSP || got.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: security headers missing", public)
		}
	}
	if css := e.raw(http.MethodGet, "/static/style.css", nil); css.Status != http.StatusOK || !strings.Contains(css.Body, "--bg") {
		t.Errorf("stylesheet without a session: %d", css.Status)
	}

	// The credential page shows the credential once, uncached.
	cred := b.mint()
	if !strings.HasPrefix(cred, "ghm_") {
		t.Fatalf("credential = %q", cred)
	}
	form := b.get("/auth/credential")
	if form.Header.Get("Cache-Control") != "no-store" || strings.Contains(form.Body, cred) {
		t.Errorf("credential form: Cache-Control %q", form.Header.Get("Cache-Control"))
	}

	// Signing out needs the page's own token.
	if p := b.post("/auth/logout", url.Values{"csrf": {"forged"}}); p.Status != http.StatusForbidden {
		t.Errorf("logout with a forged token: %d", p.Status)
	}
	if p := b.get("/"); p.Status != http.StatusOK {
		t.Fatalf("a refused logout ended the session: %d", p.Status)
	}
	session := b.cookie("ghm_session")
	if p := b.post("/auth/logout", url.Values{"csrf": {b.csrf(b.get("/"), "/auth/logout")}}); p.Status != http.StatusOK {
		t.Fatalf("logout: %d\n%s", p.Status, p.Body)
	}
	if b.cookie("ghm_session") != "" || session == "" {
		t.Error("the session cookie survived signing out")
	}
	b.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if p := b.get("/Acme/Widget"); p.Status != http.StatusFound || !strings.HasPrefix(p.Header.Get("Location"), "/auth/login?return_to=") {
		t.Errorf("after signing out: %d %q", p.Status, p.Header.Get("Location"))
	}
	// The clone credential is independent of the browser session.
	if _, err := e.git("", "2", "ls-remote", e.cloneURL("Acme/Widget.git", cred)); err != nil {
		t.Errorf("the credential stopped working at sign-out: %v", err)
	}
}

// Each request is logged, traced and counted by route template, with who
// made it, and never with a credential, a cookie or a query string.
func TestRequestReporting(t *testing.T) {
	e := newEnv(t)
	b := e.signIn()
	cred := b.mint()
	session := b.cookie("ghm_session")
	b.get("/Acme/Widget/-/blob/main/src/main.go?token=query-secret")
	e.mustGit("", "2", "ls-remote", e.cloneURL("Acme/Widget.git", cred))
	e.raw(http.MethodGet, "/Acme/Widget.git/HEAD", nil)
	e.raw(http.MethodGet, "/nope", nil)

	if err := e.trace.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	logs := e.logs.String()
	for _, private := range []string{cred, session, strings.TrimPrefix(cred, "ghm_"), "query-secret"} {
		if strings.Contains(logs, private) {
			t.Errorf("the log contains a credential, cookie or query string (%q...)", private[:8])
		}
	}
	type record struct {
		Msg, Method, Route, Subject, TraceID string
		Status                               int
	}
	seen := map[string]record{}
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if raw["msg"] != "http request" {
			continue
		}
		rec := record{Method: raw["method"].(string), Route: raw["route"].(string), Subject: raw["subject"].(string), Status: int(raw["status"].(float64))}
		rec.TraceID, _ = raw["trace_id"].(string)
		if _, ok := raw["duration_ms"]; !ok || rec.TraceID == "" {
			t.Errorf("request record without duration or trace: %v", raw)
		}
		seen[rec.Route+" "+rec.Method] = rec
	}
	for key, want := range map[string]record{
		"/{repo}/-/blob/{rev}/{path} GET":  {Status: 200, Subject: e.idpSubject()},
		"/{repo}.git/info/refs GET":        {Status: 200, Subject: e.idpSubject()},
		"/{repo}.git/git-upload-pack POST": {Status: 200, Subject: e.idpSubject()},
		"/{repo}.git/{forbidden} GET":      {Status: 403},
		"other GET":                        {Status: 302},
		"/auth/callback GET":               {Status: 303},
		"/auth/credential POST":            {Status: 200, Subject: e.idpSubject()},
	} {
		got, ok := seen[key]
		if !ok || got.Status != want.Status || got.Subject != want.Subject {
			t.Errorf("request record %q = %+v (found %v), want status %d subject %q", key, got, ok, want.Status, want.Subject)
		}
	}

	names := map[string]bool{}
	for _, span := range e.spans.GetSpans() {
		names[span.Name] = true
		for _, attr := range span.Attributes {
			if v := attr.Value.String(); strings.Contains(v, cred) || strings.Contains(v, session) || strings.Contains(v, "query-secret") {
				t.Errorf("span %s carries a secret in %s", span.Name, attr.Key)
			}
		}
	}
	for _, want := range []string{"HTTP GET /{repo}/-/blob/{rev}/{path}", "HTTP POST /{repo}.git/git-upload-pack", "HTTP GET /auth/callback"} {
		if !names[want] {
			t.Errorf("no span named %q; have %v", want, names)
		}
	}

	if n := testutil.ToFloat64(e.Metrics.HTTPRequests.WithLabelValues("/{repo}/-/blob/{rev}/{path}", "200")); n != 1 {
		t.Errorf("request counter for the blob route = %v", n)
	}
	if n := testutil.ToFloat64(e.Metrics.HTTPRequests.WithLabelValues("/{repo}.git/{forbidden}", "403")); n != 1 {
		t.Errorf("request counter for the forbidden route = %v", n)
	}
	if n := testutil.CollectAndCount(e.Metrics.HTTPDuration); n == 0 {
		t.Error("no request durations observed")
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPack.WithLabelValues("ok")); n < 2 {
		t.Errorf("upload-pack ok counter = %v", n)
	}
}

func (e *env) idpSubject() string { return "user-1" }

func TestNewRefusesIncompleteOptions(t *testing.T) {
	e := newEnv(t)
	key, err := e.Layout.SessionKey()
	if err != nil {
		t.Fatal(err)
	}
	good := Options{
		PublicURL: "https://mirror.example", OIDCIssuer: "https://idp.example", OIDCClientID: "c", OIDCClientSecret: "s", SessionKey: key,
		State: e.State, Mirror: e.Mirror, Git: e.Git,
	}
	srv, err := New(good)
	if err != nil || srv.Auth() == nil {
		t.Fatalf("New with complete options: %v", err)
	}
	for name, mutate := range map[string]func(*Options){
		"no public URL": func(o *Options) { o.PublicURL = "" },
		"no issuer":     func(o *Options) { o.OIDCIssuer = "" },
		"no client ID":  func(o *Options) { o.OIDCClientID = "" },
		"no secret":     func(o *Options) { o.OIDCClientSecret = "" },
		"no key":        func(o *Options) { o.SessionKey = nil },
		"no state":      func(o *Options) { o.State = nil },
		"no mirror":     func(o *Options) { o.Mirror = nil },
		"no git":        func(o *Options) { o.Git = nil },
	} {
		opts := good
		mutate(&opts)
		if _, err := New(opts); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

func TestNewHTTPServer(t *testing.T) {
	srv := NewHTTPServer(":8080", http.NotFoundHandler(), obs.Discard())
	if srv.Addr != ":8080" || srv.ReadHeaderTimeout <= 0 || srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 || srv.ErrorLog == nil {
		t.Errorf("server settings: %+v", srv)
	}
	// A clone may stream for hours: no overall deadline may cut it.
	if srv.WriteTimeout != 0 || srv.ReadTimeout != 0 {
		t.Errorf("overall timeouts set: read %v, write %v", srv.ReadTimeout, srv.WriteTimeout)
	}
}

// A handler that panics is answered with a 500 and reported, without the
// panic value.
func TestPanicBecomesInternalError(t *testing.T) {
	e := newEnv(t)
	boom := route{template: "other", handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom: " + secret)
	})}
	w := httptest.NewRecorder()
	rec := &recorder{ResponseWriter: w}
	e.srv.serve(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil), boom)
	if w.Code != http.StatusInternalServerError || rec.code() != http.StatusInternalServerError || strings.Contains(w.Body.String(), secret) {
		t.Errorf("panic: %d %q", w.Code, w.Body.String())
	}
	if !strings.Contains(e.logs.String(), "http handler panicked") || strings.Contains(e.logs.String(), secret) {
		t.Error("the panic was not logged, or was logged with its value")
	}

	// After the response has started there is nothing left to send.
	late := route{template: "other", handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("partial"))
		panic("late")
	})}
	w = httptest.NewRecorder()
	rec = &recorder{ResponseWriter: w}
	e.srv.serve(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil), late)
	if w.Code != http.StatusOK || w.Body.String() != "partial" || rec.bytes != 7 {
		t.Errorf("late panic: %d %q", w.Code, w.Body.String())
	}
}
