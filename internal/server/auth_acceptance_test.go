package server

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"
)

// pageRoutes is every HTML route of docs/spec.md section 7, plus paths
// that merely look static or public.
func pageRoutes(e *env) []string {
	return []string{
		"/", "/?q=widget", "/-/status",
		"/Acme/Widget", "/Acme/Widget~1",
		"/Acme/Widget/-/tree/main/src", "/Acme/Widget/-/tree/" + e.tip,
		"/Acme/Widget/-/blob/main/src/main.go", "/Acme/Widget/-/raw/main/src/main.go",
		"/Acme/Widget/-/commits/main", "/Acme/Widget/-/commit/" + e.tip,
		"/Acme/Widget/-/refs", "/Acme/Widget/-/history", "/Acme/Widget/-/snapshot/1767225610",
		"/Acme/Widget/-/bundle?at=2026-01-01T00:00:10Z",
		// Not the stylesheet and not a sign-in route, whatever they look like.
		"/static/", "/static/../Acme/Widget", "/static/style.css/../../Acme/Widget/-/raw/main/README.md",
		"/static/Acme/Widget", "/auth/", "/auth/../Acme/Widget", "/auth/login/../../Acme/Widget/-/raw/main/README.md",
		"/favicon.ico", "/robots.txt", "/Acme/Widget.git",
	}
}

// gitRoutes are the two smart-HTTP endpoints, in both spellings.
var gitRoutes = []struct{ method, target string }{
	{http.MethodGet, "/Acme/Widget.git/info/refs?service=git-upload-pack"},
	{http.MethodGet, "/Acme/Widget/info/refs?service=git-upload-pack"},
	{http.MethodGet, "/acme/widget~1.git/info/refs?service=git-upload-pack"},
	{http.MethodPost, "/Acme/Widget.git/git-upload-pack"},
	{http.MethodPost, "/Acme/Widget/git-upload-pack"},
}

// refusedPage asserts a page request was sent to sign in (or, when it is
// not a GET, simply refused) and learned nothing. A request that presents a
// bad token may also be told it has failed too often.
func refusedPage(t *testing.T, what, method string, p page, presented bool) {
	t.Helper()
	switch {
	case presented && p.Status == http.StatusTooManyRequests:
	case method == http.MethodGet || method == http.MethodHead:
		if p.Status != http.StatusFound || !strings.HasPrefix(p.Header.Get("Location"), "/auth/login") {
			t.Errorf("%s: status %d, Location %q; want a redirect to sign-in", what, p.Status, p.Header.Get("Location"))
		}
	case p.Status != http.StatusUnauthorized:
		t.Errorf("%s: status %d, want 401", what, p.Status)
	}
	leaks(t, what, p)
}

func refusedGit(t *testing.T, what string, p page, presented bool) {
	t.Helper()
	limited := presented && p.Status == http.StatusTooManyRequests
	if !limited && (p.Status != http.StatusUnauthorized || p.Header.Get("WWW-Authenticate") != `Basic realm="ghmirror"`) {
		t.Errorf("%s: status %d, WWW-Authenticate %q; want a Basic challenge", what, p.Status, p.Header.Get("WWW-Authenticate"))
	}
	leaks(t, what, p)
}

// leaks fails when a response carries repository content, and checks the
// headers every response has.
func leaks(t *testing.T, what string, p page) {
	t.Helper()
	if strings.Contains(p.Body, secret) {
		t.Errorf("%s: the response body contains repository content", what)
	}
	for name, values := range p.Header {
		if strings.Contains(strings.Join(values, " "), secret) {
			t.Errorf("%s: header %s contains repository content", what, name)
		}
	}
	if p.Header.Get("X-Content-Type-Options") != "nosniff" || p.Header.Get("Content-Security-Policy") == "" ||
		p.Header.Get("Referrer-Policy") != "same-origin" {
		t.Errorf("%s: security headers missing: %v", what, p.Header)
	}
}

func basic(password string) map[string]string {
	return map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("git:"+password))}
}

// flip changes one character in the middle of a token.
func flip(token string) string {
	i := len(token) / 2
	c := byte('A')
	if token[i] == c {
		c = 'B'
	}
	return token[:i] + string(c) + token[i+1:]
}

// Without a session or a clone credential nothing is readable: not a page,
// not a file, not a ref. Expired, tampered and cross-purpose tokens are no
// better than none.
func TestAcceptance_AuthRequired(t *testing.T) {
	e := newEnv(t)
	routes := pageRoutes(e)

	t.Run("anonymous", func(t *testing.T) {
		for _, target := range routes {
			refusedPage(t, target, http.MethodGet, e.raw(http.MethodGet, target, nil), false)
			refusedPage(t, "HEAD "+target, http.MethodHead, e.raw(http.MethodHead, target, nil), false)
			refusedPage(t, "POST "+target, http.MethodPost, e.raw(http.MethodPost, target, nil), false)
		}
		for _, r := range gitRoutes {
			refusedGit(t, r.target, e.raw(r.method, r.target, nil), false)
		}
		// A real client gets nowhere either, with no password or a wrong one.
		for _, url := range []string{e.cloneURL("Acme/Widget.git", ""), e.cloneURL("Acme/Widget.git", "ghm_guess.guess")} {
			if _, err := e.git("", "2", "ls-remote", url); err == nil {
				t.Errorf("ls-remote %s worked", url)
			}
			if _, err := e.git("", "0", "clone", "--quiet", "--bare", url, t.TempDir()+"/c.git"); err == nil {
				t.Errorf("clone %s worked", url)
			}
		}
	})

	// Before authentication a repository that exists is indistinguishable
	// from one that does not.
	t.Run("existence is not observable", func(t *testing.T) {
		same := func(a, b page) bool {
			return a.Status == b.Status && a.Body == b.Body && len(a.Header) == len(b.Header) &&
				a.Header.Get("WWW-Authenticate") == b.Header.Get("WWW-Authenticate") &&
				a.Header.Get("Content-Type") == b.Header.Get("Content-Type")
		}
		for _, pair := range [][2]string{
			{"/Acme/Widget", "/Nobody/Nowhr"},
			{"/Acme/Widget/-/raw/main/README.md", "/Nobody/Nowhr/-/raw/main/README.md"},
			{"/Acme/Widget.git/info/refs?service=git-upload-pack", "/Nobody/Nowhr.git/info/refs?service=git-upload-pack"},
			{"/Acme/Widget.git/HEAD", "/Nobody/Nowhr.git/HEAD"},
			{"/Acme/Widget.git/info/refs?service=git-receive-pack", "/Nobody/Nowhr.git/info/refs?service=git-receive-pack"},
		} {
			a, b := e.raw(http.MethodGet, pair[0], nil), e.raw(http.MethodGet, pair[1], nil)
			// The only difference allowed is the echo of the request's own path.
			a.Body = strings.NewReplacer("Acme/Widget", "X", "Acme%2FWidget", "X").Replace(a.Body)
			b.Body = strings.NewReplacer("Nobody/Nowhr", "X", "Nobody%2FNowhr", "X").Replace(b.Body)
			if !same(a, b) {
				t.Errorf("%s and %s answer differently:\n%d %q\n%d %q", pair[0], pair[1], a.Status, a.Body, b.Status, b.Body)
			}
		}
	})

	b := e.signIn()
	session := b.cookie("ghm_session")
	cred := b.mint()
	cookie := func(value string) map[string]string { return map[string]string{"Cookie": "ghm_session=" + value} }

	// The tokens are good: what follows is refused for being wrong, not
	// because the routes are broken.
	t.Run("authenticated", func(t *testing.T) {
		for _, target := range routes[:15] {
			if p := e.raw(http.MethodGet, target, cookie(session)); p.Status != http.StatusOK {
				t.Errorf("%s with a session: status %d", target, p.Status)
			}
		}
		if p := e.raw(http.MethodGet, gitRoutes[0].target, basic(cred)); p.Status != http.StatusOK {
			t.Errorf("info/refs with a credential: status %d", p.Status)
		}
		if p := e.raw(http.MethodGet, "/Acme/Widget/-/raw/main/README.md", cookie(session)); !strings.Contains(p.Body, secret) {
			t.Error("the fixture's secret is not where the test expects it")
		}
	})

	t.Run("wrong tokens", func(t *testing.T) {
		login := e.browser()
		login.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		login.get("/auth/login")
		loginState := login.cookie("ghm_login")
		if loginState == "" {
			t.Fatal("no login-state cookie to replay")
		}
		badSessions := map[string]string{
			"tampered session":              flip(session),
			"truncated session":             session[:len(session)-2],
			"clone credential as session":   cred,
			"credential payload as session": strings.TrimPrefix(cred, "ghm_"),
			"login state as session":        loginState,
			"empty":                         "",
			"garbage":                       "aaaa.bbbb",
		}
		badCredentials := map[string]string{
			"tampered credential":       flip(cred),
			"session as credential":     session,
			"prefixed session":          "ghm_" + session,
			"login state as credential": "ghm_" + loginState,
			"credential without prefix": strings.TrimPrefix(cred, "ghm_"),
			"empty password":            "",
			"garbage":                   "ghm_aaaa.bbbb",
		}
		for name, value := range badSessions {
			for _, target := range routes[:15] {
				refusedPage(t, name+" on "+target, http.MethodGet, e.raw(http.MethodGet, target, cookie(value)), true)
			}
		}
		for name, value := range badCredentials {
			for _, r := range gitRoutes {
				refusedGit(t, name+" on "+r.target, e.raw(r.method, r.target, basic(value)), true)
			}
		}
		// Each kind of token works only on its own kind of route.
		for _, r := range gitRoutes {
			refusedGit(t, "session cookie on "+r.target, e.raw(r.method, r.target, cookie(session)), false)
		}
		for _, target := range routes[:15] {
			refusedPage(t, "credential on "+target, http.MethodGet, e.raw(http.MethodGet, target, basic(cred)), false)
		}
	})

	t.Run("expired", func(t *testing.T) {
		e.Clock.Advance(12*time.Hour + time.Second)
		for _, target := range routes[:15] {
			refusedPage(t, "expired session on "+target, http.MethodGet, e.raw(http.MethodGet, target, cookie(session)), true)
		}
		// The credential outlives the session, to its own limit.
		if p := e.raw(http.MethodGet, gitRoutes[0].target, basic(cred)); p.Status != http.StatusOK {
			t.Errorf("credential after 12h: status %d", p.Status)
		}
		e.Clock.Advance(12 * time.Hour)
		for _, r := range gitRoutes {
			refusedGit(t, "expired credential on "+r.target, e.raw(r.method, r.target, basic(cred)), true)
		}
		if _, err := e.git("", "2", "ls-remote", e.cloneURL("Acme/Widget.git", cred)); err == nil {
			t.Error("an expired credential still lists refs")
		}
	})
}
