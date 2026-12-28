package auth

import (
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

// between returns what is between the first before and the next after.
func between(t *testing.T, s, before, after string) string {
	t.Helper()
	_, rest, ok := strings.Cut(s, before)
	if !ok {
		t.Fatalf("%q not found in:\n%s", before, s)
	}
	out, _, _ := strings.Cut(rest, after)
	return out
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// A browser with a cookie jar goes from a protected page through the
// identity provider and back, mints a clone credential, uses it, and signs
// out; with a client secret and with a client key.
func TestRoundTripWithCookieJar(t *testing.T) {
	for name, start := range map[string]func(*testing.T, string) *env{
		"client secret": func(t *testing.T, publicURL string) *env {
			const secret = "s3cret/+ value"
			e := newEnv(t, publicURL, func(o *Options) { o.ClientSecret = secret })
			e.idp.SetClientSecret(secret)
			return e
		},
		"client key": newStrictEnv,
	} {
		t.Run(name, func(t *testing.T) {
			var current atomic.Pointer[env]
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				current.Load().h.ServeHTTP(w, r)
			}))
			defer srv.Close()
			e := start(t, srv.URL)
			current.Store(e)

			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			browser := &http.Client{Jar: jar}
			resp, err := browser.Get(srv.URL + "/owner/repo/-/tree/main?x=1") //nolint:bodyclose // readAll closes it
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK || body != "page for Ada Lovelace (user-1)" {
				t.Fatalf("after signing in: %d %q", resp.StatusCode, body)
			}
			if got := resp.Request.URL.RequestURI(); got != "/owner/repo/-/tree/main?x=1" {
				t.Fatalf("landed on %s", got)
			}
			if e.idp.TokenHits() != 1 {
				t.Fatalf("token endpoint hits = %d", e.idp.TokenHits())
			}
			base, _ := url.Parse(srv.URL)
			var names []string
			for _, c := range jar.Cookies(base) {
				names = append(names, c.Name)
			}
			if len(names) != 1 || names[0] != sessionCookie {
				t.Fatalf("cookies after sign-in = %v, want only the session", names)
			}

			resp, err = browser.Get(srv.URL + CredentialPath) //nolint:bodyclose // readAll closes it
			if err != nil {
				t.Fatal(err)
			}
			form := readAll(t, resp)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("credential form: %d, Cache-Control %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
			}
			csrf := between(t, form, `action="/auth/credential">`+"\n"+`<input type="hidden" name="csrf" value="`, `"`)
			logout := between(t, form, `action="/auth/logout">`+"\n"+`<input type="hidden" name="csrf" value="`, `"`)
			resp, err = browser.PostForm(srv.URL+CredentialPath, url.Values{"csrf": {csrf}}) //nolint:bodyclose // readAll closes it
			if err != nil {
				t.Fatal(err)
			}
			page := readAll(t, resp)
			cred := credentialPrefix + between(t, page, "<pre><code>"+credentialPrefix, "<")
			if !strings.Contains(page, "git clone "+base.Scheme+"://git:"+cred+"@"+base.Host+"/OWNER/REPO.git") ||
				resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("credential page lacks clone instructions or no-store:\n%s", page)
			}

			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/git/info/refs", nil)
			req.SetBasicAuth("whoever", cred)
			resp, err = http.DefaultClient.Do(req) //nolint:bodyclose // readAll closes it
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK || body != "git for user-1" {
				t.Fatalf("git with the credential: %d %q", resp.StatusCode, body)
			}

			resp, err = browser.PostForm(srv.URL+LogoutPath, url.Values{"csrf": {logout}}) //nolint:bodyclose // readAll closes it
			if err != nil {
				t.Fatal(err)
			}
			if body := readAll(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Signed out") {
				t.Fatalf("logout: %d %s", resp.StatusCode, body)
			}
			if left := jar.Cookies(base); len(left) != 0 {
				t.Fatalf("cookies after logout: %v", left)
			}
			browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			resp, err = browser.Get(srv.URL + "/owner/repo") //nolint:bodyclose // readAll closes it
			if err != nil {
				t.Fatal(err)
			}
			_ = readAll(t, resp)
			if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/auth/login?return_to=%2Fowner%2Frepo" {
				t.Fatalf("after logout: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
			}
		})
	}
}

func TestCallbackWrongClientSecret(t *testing.T) {
	e := newEnv(t, testPublicURL, func(o *Options) { o.ClientSecret = "wrong" })
	e.idp.SetClientSecret("right")
	w := e.attempt("")
	if w.Code != http.StatusUnauthorized || cookie(w, e.auth.cookieName(sessionCookie)) != nil {
		t.Fatalf("callback with a wrong client secret = %d", w.Code)
	}
}

// Every way the identity provider can misbehave ends without a session.
func TestCallbackRefusesFaultyProvider(t *testing.T) {
	for _, tt := range []struct {
		name   string
		faults fakeoidc.Faults
		status int
		hits   int
	}{
		{"wrong nonce", fakeoidc.Faults{WrongNonce: true}, http.StatusUnauthorized, 1},
		{"wrong audience", fakeoidc.Faults{WrongAudience: true}, http.StatusUnauthorized, 1},
		{"wrong issuer", fakeoidc.Faults{WrongIssuer: true}, http.StatusUnauthorized, 1},
		{"expired token", fakeoidc.Faults{Expired: true}, http.StatusUnauthorized, 1},
		{"bad signature", fakeoidc.Faults{BadSignature: true}, http.StatusUnauthorized, 1},
		{"no id_token", fakeoidc.Faults{OmitIDToken: true}, http.StatusUnauthorized, 1},
		// Twice: with the secret in the header, then in the form, because
		// how the provider takes it is not known yet.
		{"token endpoint down", fakeoidc.Faults{TokenError: true}, http.StatusBadGateway, 2},
		{"tampered state", fakeoidc.Faults{TamperState: true}, http.StatusBadRequest, 0},
		{"access denied", fakeoidc.Faults{DenyAuthorize: true}, http.StatusUnauthorized, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, testPublicURL)
			e.idp.SetFaults(tt.faults)
			w := e.attempt("/wanted")
			if w.Code != tt.status {
				t.Fatalf("callback = %d, want %d: %s", w.Code, tt.status, w.Body)
			}
			if cookie(w, e.auth.cookieName(sessionCookie)) != nil {
				t.Fatal("a session cookie was set")
			}
			if c := cookie(w, e.auth.cookieName(loginCookie)); c == nil || c.MaxAge >= 0 {
				t.Fatalf("login-state cookie not cleared: %+v", c)
			}
			if body := w.Body.String(); !strings.Contains(body, "Sign-in failed") || strings.Contains(body, "script") {
				t.Fatalf("failure page: %s", body)
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("failure page may be cached")
			}
			if got := e.idp.TokenHits(); got != tt.hits {
				t.Fatalf("token endpoint hits = %d, want %d", got, tt.hits)
			}
			if got := e.failures(kindCallback); got != 1 {
				t.Fatalf("callback failures counted = %v", got)
			}
			if strings.Contains(e.logs.String(), "alert(") {
				t.Fatal("the provider's error description reached the log")
			}
		})
	}
}

// A callback without the login-state cookie that started it never reaches
// the identity provider.
func TestCallbackNeedsItsLoginState(t *testing.T) {
	e := newEnv(t, testPublicURL)
	login, idpURL := e.begin("")
	cb := e.approve(idpURL)
	state, err := e.auth.parseLoginState(login.Value)
	if err != nil {
		t.Fatal(err)
	}
	tampered := *login
	tampered.Value = "A" + login.Value[1:]
	session := e.signIn()
	asLogin := &http.Cookie{Name: login.Name, Value: session.Value}
	hits := e.idp.TokenHits()

	for name, w := range map[string]*httptest.ResponseRecorder{
		"no cookie":          e.get(cb),
		"tampered cookie":    e.get(cb, &tampered),
		"session as login":   e.get(cb, asLogin),
		"other state":        e.get(CallbackPath+"?code=x&state=other", login),
		"empty state":        e.get(CallbackPath+"?code=x", login),
		"no code":            e.get(CallbackPath+"?state="+state.State, login),
		"unrecognised error": e.get(CallbackPath+"?error=%3Cb%3E&state="+state.State, login),
	} {
		if w.Code != http.StatusBadRequest && w.Code != http.StatusUnauthorized {
			t.Errorf("%s: callback = %d", name, w.Code)
		}
		if cookie(w, e.auth.cookieName(sessionCookie)) != nil {
			t.Errorf("%s: a session cookie was set", name)
		}
	}
	if e.idp.TokenHits() != hits {
		t.Fatal("a refused callback reached the token endpoint")
	}

	// Past its ten minutes the cookie is refused, again without a call.
	e2 := newEnv(t, testPublicURL)
	login, idpURL = e2.begin("")
	cb = e2.approve(idpURL)
	e2.clock.Advance(loginStateTTL)
	if w := e2.get(cb, login); w.Code != http.StatusBadRequest || e2.idp.TokenHits() != 0 {
		t.Fatalf("expired login state: %d, hits %d", w.Code, e2.idp.TokenHits())
	}

	// A completed callback cannot be replayed: the code is spent.
	e3 := newEnv(t, testPublicURL)
	login, idpURL = e3.begin("")
	cb = e3.approve(idpURL)
	if w := e3.get(cb, login); w.Code != http.StatusSeeOther {
		t.Fatalf("first callback = %d", w.Code)
	}
	if w := e3.get(cb, login); w.Code != http.StatusUnauthorized || cookie(w, e3.auth.cookieName(sessionCookie)) != nil {
		t.Fatalf("replayed callback = %d", w.Code)
	}
}

func TestLoginReturnTo(t *testing.T) {
	e := newEnv(t, testPublicURL)
	for _, bad := range []string{
		"https://evil.example/", "//evil.example", "/\\evil.example", "\\\\evil.example", "http:evil",
		"javascript:alert(1)", "/ok\\path", "/a\nb", "/a\x00b", "evil", "/%2F/evil.example", "/" + strings.Repeat("a", maxReturnTo),
	} {
		w := e.get(LoginPath + "?return_to=" + url.QueryEscape(bad))
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" ||
			cookie(w, e.auth.cookieName(loginCookie)) != nil {
			t.Errorf("return_to %q: %d, Location %q", bad, w.Code, w.Header().Get("Location"))
		}
	}
	for in, want := range map[string]string{
		"":                           "/",
		"/":                          "/",
		"/o/r/-/tree/main/a%20b?x=1": "/o/r/-/tree/main/a%20b?x=1",
		"/auth/credential":           "/auth/credential",
		"/auth/login?return_to=/x":   "/",
		"/auth/callback?code=1":      "/",
	} {
		w := e.attempt(in)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
			t.Errorf("return_to %q: %d -> %q, want %q", in, w.Code, w.Header().Get("Location"), want)
		}
	}
	if w := e.serve(request{method: http.MethodPost, target: LoginPath}); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST login = %d", w.Code)
	}
	if w := e.get("/auth/other"); w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("unknown auth route = %d", w.Code)
	}
}

func TestDiscoveryFailureAndRecovery(t *testing.T) {
	e := newEnv(t, testPublicURL)
	e.idp.SetFaults(fakeoidc.Faults{DiscoveryError: true})
	if err := e.auth.Discover(t.Context()); err == nil {
		t.Fatal("Discover succeeded against a broken provider")
	}
	if w := e.get(LoginPath); w.Code != http.StatusBadGateway {
		t.Fatalf("login while the provider is down = %d", w.Code)
	}
	e.idp.SetFaults(fakeoidc.Faults{})
	// The failure is remembered briefly, so requests do not pile up on a
	// provider that is down...
	if w := e.get(LoginPath); w.Code != http.StatusBadGateway {
		t.Fatalf("login right after a failed discovery = %d", w.Code)
	}
	// ...and retried afterwards.
	e.clock.Advance(discoveryRetry)
	if w := e.get(LoginPath); w.Code != http.StatusFound {
		t.Fatalf("login after the provider recovered = %d", w.Code)
	}
	if err := e.auth.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}

	// An explicit Discover does not wait.
	e2 := newEnv(t, testPublicURL)
	e2.idp.SetFaults(fakeoidc.Faults{DiscoveryError: true})
	if err := e2.auth.Discover(t.Context()); err == nil {
		t.Fatal("Discover succeeded")
	}
	e2.idp.SetFaults(fakeoidc.Faults{})
	if err := e2.auth.Discover(t.Context()); err != nil {
		t.Fatalf("explicit Discover after recovery: %v", err)
	}

	// A callback that cannot reach the provider fails without counting
	// against the client: a second Auth with the same key shares the
	// login state but has never discovered anything.
	e3 := newEnv(t, testPublicURL)
	login, idpURL := e3.begin("")
	cb := e3.approve(idpURL)
	e3.idp.SetFaults(fakeoidc.Faults{DiscoveryError: true})
	fresh, err := New(Options{
		PublicURL: testPublicURL, Issuer: e3.idp.URL, ClientID: e3.idp.ClientID, ClientSecret: "s", Key: testKey(), Clock: e3.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, cb, nil)
	r.AddCookie(login)
	w := httptest.NewRecorder()
	fresh.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway || e3.idp.TokenHits() != 0 {
		t.Fatalf("callback while discovery is down = %d", w.Code)
	}
}

func TestCookieAttributes(t *testing.T) {
	for _, tt := range []struct {
		public string
		prefix string
		secure bool
	}{
		{testPublicURL, hostPrefix, true},
		{"http://localhost:8080", "", false},
	} {
		e := newEnv(t, tt.public)
		if warned := strings.Contains(e.logs.String(), "plain http"); warned == tt.secure {
			t.Errorf("%s: plain-http warning logged = %v", tt.public, warned)
		}
		login, idpURL := e.begin("")
		w := e.get(e.approve(idpURL), login)
		session := cookie(w, tt.prefix+sessionCookie)
		if session == nil {
			t.Fatalf("%s: no session cookie named %s", tt.public, tt.prefix+sessionCookie)
		}
		for name, c := range map[string]*http.Cookie{"login": login, "session": session} {
			if c.Name != tt.prefix+"ghm_"+name || c.Secure != tt.secure || !c.HttpOnly ||
				c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" {
				t.Errorf("%s: %s cookie attributes: %+v", tt.public, name, c)
			}
		}
		if login.MaxAge != int(loginStateTTL/time.Second) || session.MaxAge != int(sessionTTL/time.Second) {
			t.Errorf("%s: MaxAge login %d, session %d", tt.public, login.MaxAge, session.MaxAge)
		}
	}
}
