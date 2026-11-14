package auth

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestRequireSession(t *testing.T) {
	e := newEnv(t, testPublicURL)
	name := e.auth.cookieName(sessionCookie)

	// Nothing presented: a redirect that comes back, and no failure.
	w := e.get("/o/r/-/blob/main/a%20b.txt?plain=1")
	if w.Code != http.StatusFound ||
		w.Header().Get("Location") != "/auth/login?return_to=%2Fo%2Fr%2F-%2Fblob%2Fmain%2Fa%2520b.txt%3Fplain%3D1" {
		t.Fatalf("anonymous GET: %d -> %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.serve(request{method: http.MethodHead, target: "/x"}); w.Code != http.StatusFound {
		t.Fatalf("anonymous HEAD = %d", w.Code)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if w := e.serve(request{method: method, target: "/x"}); w.Code != http.StatusUnauthorized || w.Body.Len() > 100 {
			t.Fatalf("anonymous %s = %d", method, w.Code)
		}
	}
	// A URL that could not be a return_to is left out of the redirect.
	for _, target := range []string{"/" + strings.Repeat("a", maxReturnTo), "//evil.example/x"} {
		if w := e.get(target); w.Code != http.StatusFound || w.Header().Get("Location") != LoginPath {
			t.Fatalf("GET %.20s...: %d -> %q", target, w.Code, w.Header().Get("Location"))
		}
	}
	if e.failures(kindSession) != 0 {
		t.Fatal("requests without a cookie were counted as failures")
	}

	session := e.signIn()
	w = e.get("/page", session)
	if w.Code != http.StatusOK || w.Body.String() != "page for Ada Lovelace (user-1)" {
		t.Fatalf("with a session: %d %q", w.Code, w.Body)
	}
	if w := e.serve(request{method: http.MethodPost, target: "/page", cookies: []*http.Cookie{session}}); w.Code != http.StatusOK {
		t.Fatalf("POST with a session = %d", w.Code)
	}

	// Tampered payload, tampered MAC, garbage: refused, counted, and the
	// cookie is dropped so the browser does not keep failing.
	payload, mac, _ := strings.Cut(session.Value, ".")
	forged, err := signer{key: []byte(strings.Repeat("k", 32))}.seal(purposeSession,
		map[string]any{"sub": "user-1", "name": "Mallory", "exp": t0.Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	bad := []string{
		"A" + payload[1:] + "." + mac,
		payload + "." + "A" + mac[1:],
		payload, payload + ".", "." + mac, "garbage", forged,
		session.Value + "=", session.Value + "A",
	}
	for i, value := range bad {
		w := e.get("/page", &http.Cookie{Name: name, Value: value})
		if w.Code != http.StatusFound {
			t.Errorf("bad cookie %d: %d", i, w.Code)
		}
		if c := cookie(w, name); c == nil || c.MaxAge >= 0 {
			t.Errorf("bad cookie %d was not cleared", i)
		}
	}
	if got := e.failures(kindSession); got != float64(len(bad)) {
		t.Fatalf("session failures = %v, want %d", got, len(bad))
	}
}

func TestSessionExpiresAfterTwelveHours(t *testing.T) {
	e := newEnv(t, testPublicURL)
	session := e.signIn()
	e.clock.Advance(sessionTTL - time.Second)
	w := e.get("/page", session)
	if w.Code != http.StatusOK {
		t.Fatalf("one second before expiry = %d", w.Code)
	}
	e.clock.Advance(time.Second)
	if w := e.get("/page", session); w.Code != http.StatusFound {
		t.Fatalf("at expiry = %d", w.Code)
	}
	if !strings.Contains(e.logs.String(), `"reason":"expired"`) {
		t.Fatal("expiry was not logged as such")
	}
	if strings.Contains(e.logs.String(), session.Value) {
		t.Fatal("the session cookie reached the log")
	}
}

// A token of one purpose is never accepted for another.
func TestTokensDoNotCrossPurposes(t *testing.T) {
	e := newEnv(t, testPublicURL)
	a := e.auth
	login, _ := e.begin("")
	session := e.signIn()
	cred := e.mint(session)
	bare := strings.TrimPrefix(cred, credentialPrefix)

	sessionName, loginName := a.cookieName(sessionCookie), a.cookieName(loginCookie)
	for name, w := range map[string]int{
		"login state as session":       e.get("/page", &http.Cookie{Name: sessionName, Value: login.Value}).Code,
		"credential as session":        e.get("/page", &http.Cookie{Name: sessionName, Value: cred}).Code,
		"bare credential as session":   e.get("/page", &http.Cookie{Name: sessionName, Value: bare}).Code,
		"session as login state":       e.get(CallbackPath+"?code=x&state=x", &http.Cookie{Name: loginName, Value: session.Value}).Code,
		"credential as login state":    e.get(CallbackPath+"?code=x&state=x", &http.Cookie{Name: loginName, Value: bare}).Code,
		"session as credential":        e.serve(request{target: "/git/x", basic: session.Value}).Code,
		"prefixed session as cred":     e.serve(request{target: "/git/x", basic: credentialPrefix + session.Value}).Code,
		"prefixed login state as cred": e.serve(request{target: "/git/x", basic: credentialPrefix + login.Value}).Code,
		"session cookie on git route":  e.serve(request{target: "/git/x", cookies: []*http.Cookie{session}}).Code,
	} {
		if w == http.StatusOK || w == http.StatusSeeOther {
			t.Errorf("%s was accepted (%d)", name, w)
		}
	}
	// The same at the parser level, in every direction.
	if _, err := a.parseSession(login.Value); err == nil {
		t.Error("parseSession accepted a login state")
	}
	if _, err := a.parseSession(bare); err == nil {
		t.Error("parseSession accepted a credential")
	}
	if _, err := a.parseLoginState(session.Value); err == nil {
		t.Error("parseLoginState accepted a session")
	}
	if _, err := a.parseCredential(credentialPrefix + session.Value); err == nil {
		t.Error("parseCredential accepted a session")
	}
	// CSRF tokens are bound to their purpose and to the session.
	logout := a.signer.csrf(purposeCSRFLogout, session.Value)
	if a.signer.checkCSRF(purposeCSRFCredential, session.Value, logout) ||
		a.signer.checkCSRF(purposeCSRFLogout, session.Value+"x", logout) ||
		!a.signer.checkCSRF(purposeCSRFLogout, session.Value, logout) {
		t.Error("CSRF token is not bound to purpose and session")
	}
	// Another key verifies nothing.
	other := newEnv(t, testPublicURL, func(o *Options) { o.Key = []byte(strings.Repeat("z", 40)) })
	if w := other.get("/page", session); w.Code == http.StatusOK {
		t.Error("a session signed with another key was accepted")
	}
	if w := other.serve(request{target: "/git/x", basic: cred}); w.Code != http.StatusUnauthorized {
		t.Errorf("a credential signed with another key: %d", w.Code)
	}
}

func TestPostsNeedTheCSRFToken(t *testing.T) {
	e := newEnv(t, testPublicURL)
	session := e.signIn()
	cookies := []*http.Cookie{session}
	logout := e.auth.signer.csrf(purposeCSRFLogout, session.Value)
	mint := e.auth.signer.csrf(purposeCSRFCredential, session.Value)
	foreign := http.Header{"Origin": {"https://evil.example"}}
	own := http.Header{"Origin": {testPublicURL}}

	refused := 0
	for name, rq := range map[string]request{
		"mint without token":       {target: CredentialPath, form: url.Values{}},
		"mint with wrong token":    {target: CredentialPath, form: url.Values{"csrf": {"nope"}}},
		"mint with logout token":   {target: CredentialPath, form: url.Values{"csrf": {logout}}},
		"mint cross-origin":        {target: CredentialPath, form: url.Values{"csrf": {mint}}, header: foreign},
		"mint with null origin":    {target: CredentialPath, form: url.Values{"csrf": {mint}}, header: http.Header{"Origin": {"null"}}},
		"mint with token in query": {target: CredentialPath + "?csrf=" + mint, form: url.Values{}},
		"mint with a huge body":    {target: CredentialPath, form: url.Values{"csrf": {mint}, "pad": {strings.Repeat("x", maxFormBytes)}}},
		"logout without token":     {target: LogoutPath, form: url.Values{}},
		"logout with mint token":   {target: LogoutPath, form: url.Values{"csrf": {mint}}},
		"logout cross-origin":      {target: LogoutPath, form: url.Values{"csrf": {logout}}, header: foreign},
	} {
		rq.method, rq.cookies = http.MethodPost, cookies
		w := e.serve(rq)
		refused++
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), credentialPrefix) {
			t.Errorf("%s: %d", name, w.Code)
		}
		if c := cookie(w, session.Name); c != nil {
			t.Errorf("%s: the session cookie was touched", name)
		}
	}
	if got := e.failures(kindCSRF); got != float64(refused) {
		t.Fatalf("CSRF failures = %v, want %d", got, refused)
	}
	// The session survived all of it, and the real forms work, with or
	// without an Origin header of our own.
	if w := e.get("/page", session); w.Code != http.StatusOK {
		t.Fatalf("session after refused POSTs = %d", w.Code)
	}
	w := e.serve(request{method: http.MethodPost, target: CredentialPath, cookies: cookies, header: own, form: url.Values{"csrf": {mint}}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), credentialPrefix) {
		t.Fatalf("mint with the token = %d", w.Code)
	}
	// Without a session the credential routes give nothing away.
	if w := e.get(CredentialPath); w.Code != http.StatusFound || w.Header().Get("Location") != "/auth/login?return_to=%2Fauth%2Fcredential" {
		t.Fatalf("anonymous credential form: %d -> %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.serve(request{method: http.MethodPost, target: CredentialPath, form: url.Values{"csrf": {mint}}}); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous mint = %d", w.Code)
	}
	if w := e.serve(request{method: http.MethodDelete, target: CredentialPath, cookies: cookies}); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE credential = %d", w.Code)
	}
}

func TestLogout(t *testing.T) {
	e := newEnv(t, testPublicURL)
	session := e.signIn()
	if w := e.get(LogoutPath, session); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
		t.Fatalf("GET logout = %d", w.Code)
	}
	w := e.serve(request{
		method: http.MethodPost, target: LogoutPath, cookies: []*http.Cookie{session},
		form: url.Values{"csrf": {e.auth.signer.csrf(purposeCSRFLogout, session.Value)}},
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Signed out") {
		t.Fatalf("logout = %d", w.Code)
	}
	if c := cookie(w, session.Name); c == nil || c.MaxAge >= 0 || c.Value != "" {
		t.Fatalf("logout did not clear the session cookie: %+v", c)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	// Signing out twice, or with a dead cookie, is harmless and needs no
	// token: there is no session to protect.
	stale := &http.Cookie{Name: session.Name, Value: "stale"}
	for _, cookies := range [][]*http.Cookie{nil, {stale}} {
		w := e.serve(request{method: http.MethodPost, target: LogoutPath, cookies: cookies, form: url.Values{}})
		if w.Code != http.StatusOK {
			t.Fatalf("logout without a session = %d", w.Code)
		}
	}
}

func TestCredentialPages(t *testing.T) {
	e := newEnv(t, testPublicURL)
	e.idp.SetUser(fakeUser(`<script>alert("x")</script>`))
	session := e.signIn()
	w := e.get(CredentialPath, session)
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(body, "<script") || !strings.Contains(body, "&lt;script&gt;") {
		t.Fatalf("credential form does not escape the display name: %d\n%s", w.Code, body)
	}
	for _, want := range []string{
		`<link rel="stylesheet" href="/static/style.css">`, `name="viewport"`, `<header class="top">`,
		`method="post" action="/auth/credential"`, `method="post" action="/auth/logout"`, "24 hours",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("credential form lacks %q", want)
		}
	}
	if strings.Contains(body, "style=") || strings.Contains(body, "onclick") {
		t.Error("inline style or script on the page")
	}
	if w := e.serve(request{method: http.MethodHead, target: CredentialPath, cookies: []*http.Cookie{session}}); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("HEAD credential form: %d, %d bytes", w.Code, w.Body.Len())
	}

	cred := e.mint(session)
	if !strings.HasPrefix(cred, credentialPrefix) || strings.Count(cred, ".") != 1 {
		t.Fatalf("credential %q does not have the form ghm_<payload>.<mac>", cred)
	}
	if strings.Contains(e.logs.String(), cred) || strings.Contains(e.logs.String(), strings.TrimPrefix(cred, credentialPrefix)) {
		t.Fatal("the credential reached the log")
	}
}
