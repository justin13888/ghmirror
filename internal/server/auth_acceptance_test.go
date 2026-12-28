package server

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// targets lists the request targets of GET examples.
func targets(examples []example) []string {
	var out []string
	for _, ex := range examples {
		if ex.method == http.MethodGet {
			out = append(out, ex.target)
		}
	}
	return out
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
	if p.Header.Get("X-Content-Type-Options") != "nosniff" || p.Header.Get("Content-Security-Policy") != specCSP ||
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

// The whole of what may answer without a session or a clone credential:
// the three sign-in routes and the stylesheet, which serve nothing mirrored,
// and the fixed refusal of git services other than upload-pack. Making a
// route public is a security decision; it has to be made here as well as in
// Routes, or TestAcceptance_AuthRequired fails.
var (
	withoutAuthentication = map[string]Access{
		"/auth/login":             AccessPublic,
		"/auth/callback":          AccessPublic,
		"/auth/logout":            AccessPublic,
		"/static/style.css":       AccessPublic,
		"/{repo}.git/{forbidden}": AccessRefused,
	}
	withCredential = []string{
		"/{repo}.git/info/refs", "/{repo}.git/git-upload-pack",
		"/{repo}.git/info/lfs/objects/batch", "/{repo}.git/info/lfs/objects/{oid}",
	}
)

// pinnedRoutes checks the route table against the lists above and returns
// example requests by what they must need according to those lists, not to
// the table: session routes that serve a page, session routes of the
// catch-all, credential routes, and the ones open to anyone.
func pinnedRoutes(t *testing.T, e *env) (served, other, git, open []example) {
	t.Helper()
	all := examples(e)
	seen := map[string]bool{}
	for _, info := range Routes() {
		seen[info.Template] = true
		if len(all[info.Template]) == 0 {
			t.Fatalf("route %q has no example request: add one to examples()", info.Template)
		}
		want, isOpen := withoutAuthentication[info.Template]
		switch {
		case isOpen:
			open = append(open, all[info.Template]...)
		case slices.Contains(withCredential, info.Template):
			want = AccessCredential
			git = append(git, all[info.Template]...)
		case info.Template == "other":
			want = AccessSession
			other = append(other, all[info.Template]...)
		default:
			want = AccessSession
			served = append(served, all[info.Template]...)
		}
		if info.Access != want {
			t.Errorf("the route table serves %q with access %d, the acceptance criterion allows %d: nothing may be readable without a session or a credential",
				info.Template, info.Access, want)
		}
	}
	for template := range withoutAuthentication {
		if !seen[template] {
			t.Errorf("%q is listed as open but is not in the route table", template)
		}
	}
	return served, other, git, open
}

// Without a session, a clone credential or a machine token nothing is
// readable: not a page, not a file, not a ref. Expired, tampered and
// cross-purpose tokens are no better than none.
func TestAcceptance_AuthRequired(t *testing.T) {
	e := newLFSEnv(t)
	// Not from the route table's own word: which routes need what is
	// pinned here, and every other one is treated as needing a session
	// whatever the table says (pages is those that serve a page, routes
	// adds everything that falls to the catch-all).
	served, other, gitRoutes, open := pinnedRoutes(t, e)
	pages := targets(served)
	routes := append(targets(served), targets(other)...)

	t.Run("anonymous", func(t *testing.T) {
		for _, target := range routes {
			refusedPage(t, target, http.MethodGet, e.raw(http.MethodGet, target, nil), false)
			refusedPage(t, "HEAD "+target, http.MethodHead, e.raw(http.MethodHead, target, nil), false)
			refusedPage(t, "POST "+target, http.MethodPost, e.raw(http.MethodPost, target, nil), false)
		}
		for _, r := range gitRoutes {
			refusedGit(t, r.target, e.raw(r.method, r.target, nil), false)
		}
		// What does answer without authentication says nothing mirrored.
		for _, r := range open {
			leaks(t, r.method+" "+r.target, e.raw(r.method, r.target, nil))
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
		for _, target := range pages {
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
			"machine token, not on":     e.idp.IssueMachineToken(machineToken(e)),
		}
		for name, value := range badSessions {
			for _, target := range pages {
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
		for _, target := range pages {
			refusedPage(t, "credential on "+target, http.MethodGet, e.raw(http.MethodGet, target, basic(cred)), false)
		}
	})

	t.Run("expired", func(t *testing.T) {
		e.Clock.Advance(12*time.Hour + time.Second)
		for _, target := range pages {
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
