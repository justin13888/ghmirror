package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const testPublicURL = "https://mirror.example"

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// env is an Auth wired to a fake identity provider and a fake clock, in
// front of one browser page and one git-like route.
type env struct {
	t       *testing.T
	idp     *fakeoidc.Provider
	clock   *clock.Fake
	metrics *obs.Metrics
	logs    *lockedBuffer
	auth    *Auth
	h       http.Handler
}

func testKey() []byte { return bytes.Repeat([]byte{0x42}, 32) }

func newEnv(t *testing.T, publicURL string, mutate ...func(*Options)) *env {
	t.Helper()
	e := &env{t: t, idp: fakeoidc.New(t), clock: clock.NewFake(t0), metrics: obs.NewMetrics(), logs: &lockedBuffer{}}
	e.idp.SetNow(e.clock.Now)
	e.idp.SetClientSecret(fakeoidc.DefaultClientSecret)
	opts := Options{
		PublicURL:    publicURL,
		Issuer:       e.idp.URL,
		ClientID:     e.idp.ClientID,
		ClientSecret: fakeoidc.DefaultClientSecret,
		Key:          testKey(),
		Clock:        e.clock,
		Logger:       obs.NewLogger(e.logs, slog.LevelDebug),
		Metrics:      e.metrics,
	}
	for _, m := range mutate {
		m(&opts)
	}
	a, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	e.auth = a
	git := a.RequireCredential(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := IdentityFrom(r.Context())
		_, _ = io.WriteString(w, "git for "+id.Subject)
	}))
	page := a.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := IdentityFrom(r.Context())
		_, _ = io.WriteString(w, "page for "+id.Name+" ("+id.Subject+")")
	}))
	authHandler := a.Handler()
	// No ServeMux: it would clean paths before the middleware sees them.
	e.h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/auth/"):
			authHandler.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/git/"):
			git.ServeHTTP(w, r)
		default:
			page.ServeHTTP(w, r)
		}
	})
	return e
}

// newStrictEnv is newEnv with a client key, at a provider that enforces
// FAPI 2.0.
func newStrictEnv(t *testing.T, publicURL string) *env {
	t.Helper()
	key, err := newSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, publicURL, func(o *Options) { o.ClientSecret, o.ClientKey = "", &ClientKey{key} })
	e.idp.RequireClientKey(key.private.Public().(ed25519.PublicKey))
	return e
}

// request describes one request served straight by the handler.
type request struct {
	method  string
	target  string
	cookies []*http.Cookie
	form    url.Values
	header  http.Header
	remote  string
	basic   string // password of HTTP Basic, when non-empty
	ctx     context.Context
}

func (e *env) serve(rq request) *httptest.ResponseRecorder {
	e.t.Helper()
	if rq.method == "" {
		rq.method = http.MethodGet
	}
	var body io.Reader
	if rq.form != nil {
		body = strings.NewReader(rq.form.Encode())
	}
	r := httptest.NewRequest(rq.method, rq.target, body)
	if rq.form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range rq.header {
		r.Header[k] = v
	}
	for _, c := range rq.cookies {
		r.AddCookie(c)
	}
	if rq.remote != "" {
		r.RemoteAddr = rq.remote
	}
	if rq.basic != "" {
		r.SetBasicAuth("anyone", rq.basic)
	}
	if rq.ctx != nil {
		r = r.WithContext(rq.ctx)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *env) get(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.serve(request{target: target, cookies: cookies})
}

// cookie returns the cookie the response set, nil when it did not.
func cookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// begin starts a sign-in and returns the login-state cookie and the
// identity provider URL the browser is sent to.
func (e *env) begin(returnTo string) (*http.Cookie, string) {
	e.t.Helper()
	target := LoginPath
	if returnTo != "" {
		target += "?return_to=" + url.QueryEscape(returnTo)
	}
	w := e.get(target)
	if w.Code != http.StatusFound {
		e.t.Fatalf("GET %s = %d, want 302: %s", target, w.Code, w.Body)
	}
	c := cookie(w, e.auth.cookieName(loginCookie))
	if c == nil || c.Value == "" {
		e.t.Fatal("login did not set the login-state cookie")
	}
	return c, w.Header().Get("Location")
}

// approve visits the identity provider as the browser would and returns
// the callback request target (path and query) it redirects to.
func (e *env) approve(idpURL string) string {
	e.t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(idpURL)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("identity provider answered %d: %s", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		e.t.Fatal(err)
	}
	if got := loc.Scheme + "://" + loc.Host + loc.Path; got != e.auth.origin+CallbackPath {
		e.t.Fatalf("identity provider redirected to %s", got)
	}
	return loc.RequestURI()
}

// attempt runs a whole sign-in and returns the callback's response.
func (e *env) attempt(returnTo string) *httptest.ResponseRecorder {
	e.t.Helper()
	login, idpURL := e.begin(returnTo)
	return e.get(e.approve(idpURL), login)
}

// signIn signs in and returns the session cookie.
func (e *env) signIn() *http.Cookie {
	e.t.Helper()
	w := e.attempt("")
	if w.Code != http.StatusSeeOther {
		e.t.Fatalf("callback = %d, want 303: %s", w.Code, w.Body)
	}
	c := cookie(w, e.auth.cookieName(sessionCookie))
	if c == nil || c.Value == "" {
		e.t.Fatal("callback did not set the session cookie")
	}
	return &http.Cookie{Name: c.Name, Value: c.Value}
}

// mint posts the credential form and returns the clone credential.
func (e *env) mint(session *http.Cookie) string {
	e.t.Helper()
	w := e.serve(request{
		method: http.MethodPost, target: CredentialPath, cookies: []*http.Cookie{session},
		form: url.Values{"csrf": {e.auth.signer.csrf(purposeCSRFCredential, session.Value)}},
	})
	if w.Code != http.StatusOK {
		e.t.Fatalf("POST %s = %d: %s", CredentialPath, w.Code, w.Body)
	}
	body := w.Body.String()
	_, rest, ok := strings.Cut(body, "<pre><code>"+credentialPrefix)
	if !ok {
		e.t.Fatalf("no credential on the page: %s", body)
	}
	cred, _, _ := strings.Cut(rest, "<")
	return credentialPrefix + cred
}

// failures reads ghmirror_auth_failures_total for one kind.
func (e *env) failures(kind string) float64 {
	e.t.Helper()
	families, err := e.metrics.Registry().Gather()
	if err != nil {
		e.t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "ghmirror_auth_failures_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "kind" && l.GetValue() == kind {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func fakeUser(name string) fakeoidc.User {
	return fakeoidc.User{Subject: "user-2", Name: name}
}
