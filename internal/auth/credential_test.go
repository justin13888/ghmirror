package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

func TestRequireCredential(t *testing.T) {
	e := newEnv(t, testPublicURL)
	cred := e.mint(e.signIn())

	// git's first request carries no credentials: challenged, not counted.
	w := e.get("/git/info/refs")
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != `Basic realm="ghmirror"` {
		t.Fatalf("anonymous: %d, challenge %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	if e.failures(kindCredential) != 0 {
		t.Fatal("an anonymous probe was counted as a failure")
	}

	w = e.serve(request{target: "/git/info/refs", basic: cred})
	if w.Code != http.StatusOK || w.Body.String() != "git for user-1" {
		t.Fatalf("with the credential: %d %q", w.Code, w.Body)
	}

	payload, mac, _ := strings.Cut(strings.TrimPrefix(cred, credentialPrefix), ".")
	bad := []string{
		"hunter2",
		strings.TrimPrefix(cred, credentialPrefix), // no prefix
		credentialPrefix + "A" + payload[1:] + "." + mac,
		credentialPrefix + payload + "." + "A" + mac[1:],
		credentialPrefix + payload,
		credentialPrefix + payload + "." + mac + "A",
		credentialPrefix + strings.Repeat("A", maxTokenLen+1),
	}
	for i, password := range bad {
		w := e.serve(request{target: "/git/info/refs", basic: password})
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("bad credential %d: %d", i, w.Code)
		}
	}
	if got := e.failures(kindCredential); got != float64(len(bad)) {
		t.Fatalf("credential failures = %v, want %d", got, len(bad))
	}
	// A Bearer token, or the credential as the user name, is no credential.
	r := request{target: "/git/info/refs", header: http.Header{"Authorization": {"Bearer " + cred}}}
	if w := e.serve(r); w.Code != http.StatusUnauthorized {
		t.Fatalf("Bearer = %d", w.Code)
	}
	for _, c := range bad {
		if strings.Contains(e.logs.String(), c) {
			t.Fatal("a presented password reached the log")
		}
	}
}

func TestCredentialExpiresAfterADay(t *testing.T) {
	e := newEnv(t, testPublicURL)
	cred := e.mint(e.signIn())
	e.clock.Advance(credentialTTL - time.Second)
	if w := e.serve(request{target: "/git/x", basic: cred}); w.Code != http.StatusOK {
		t.Fatalf("one second before expiry = %d", w.Code)
	}
	e.clock.Advance(time.Second)
	if w := e.serve(request{target: "/git/x", basic: cred}); w.Code != http.StatusUnauthorized {
		t.Fatalf("at expiry = %d", w.Code)
	}
}

// Failures turn into 429 once an address is over the limit, but a valid
// credential or session from that address is never refused.
func TestLimiterNeverRefusesValidCredentials(t *testing.T) {
	e := newEnv(t, testPublicURL)
	session := e.signIn()
	cred := e.mint(session)
	const addr = "203.0.113.7:4000"
	for i := range perAddrLimit {
		if w := e.serve(request{target: "/git/x", basic: "wrong", remote: addr}); w.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i+1, w.Code)
		}
	}
	w := e.serve(request{target: "/git/x", basic: "wrong", remote: addr})
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "60" || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("over the limit: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if e.failures(kindRateLimited) != 1 {
		t.Fatalf("rate_limited = %v", e.failures(kindRateLimited))
	}
	// Bad session cookies from there are limited too, as a page.
	stale := &http.Cookie{Name: session.Name, Value: "stale"}
	w = e.serve(request{target: "/page", cookies: []*http.Cookie{stale}, remote: addr})
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "Too many") || cookie(w, session.Name) == nil {
		t.Fatalf("stale session over the limit: %d", w.Code)
	}
	// Valid ones still pass; so does an anonymous probe; so does another
	// address that fails for the first time.
	if w := e.serve(request{target: "/git/x", basic: cred, remote: addr}); w.Code != http.StatusOK {
		t.Fatalf("valid credential from a limited address = %d", w.Code)
	}
	if w := e.serve(request{target: "/page", cookies: []*http.Cookie{session}, remote: addr}); w.Code != http.StatusOK {
		t.Fatalf("valid session from a limited address = %d", w.Code)
	}
	if w := e.serve(request{target: "/git/x", remote: addr}); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous probe from a limited address = %d", w.Code)
	}
	if w := e.serve(request{target: "/git/x", basic: "wrong", remote: "203.0.113.8:1"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("first failure of another address = %d", w.Code)
	}
	// Later in the window the wait is shorter; a new window starts clean.
	e.clock.Advance(45 * time.Second)
	if w := e.serve(request{target: "/git/x", basic: "wrong", remote: addr}); w.Header().Get("Retry-After") != "15" {
		t.Fatalf("Retry-After = %q, want 15", w.Header().Get("Retry-After"))
	}
	e.clock.Advance(15 * time.Second)
	if w := e.serve(request{target: "/git/x", basic: "wrong", remote: addr}); w.Code != http.StatusUnauthorized {
		t.Fatalf("after the window = %d", w.Code)
	}
}

func TestLimiterKeysAndGlobalBucket(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.1:1234":              "192.0.2.1",
		"[::ffff:192.0.2.1]:1234":     "192.0.2.1",
		"[2001:db8:1:2:3:4:5:6]:443":  "2001:db8:1:2::/64",
		"[2001:db8:1:2::1]:443":       "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:443":       "2001:db8:1:3::/64",
		"[fe80::1%eth0]:1":            "fe80::/64",
		"192.0.2.9":                   "192.0.2.9",
		"@":                           "unknown",
		"":                            "unknown",
		"X-Forwarded-For: 192.0.2.1":  "unknown",
		"[2001:db8:1:2:ffff::1]:8080": "2001:db8:1:2::/64",
	} {
		if got := clientKey(in); got != want {
			t.Errorf("clientKey(%q) = %q, want %q", in, got, want)
		}
	}

	// Hosts of one IPv6 /64 share a bucket; a forwarded-for header is not
	// an address.
	e := newEnv(t, testPublicURL)
	for i := range perAddrLimit {
		remote := fmt.Sprintf("[2001:db8:1:2::%x]:443", i+1)
		forged := http.Header{"X-Forwarded-For": {fmt.Sprintf("198.51.100.%d", i)}}
		if w := e.serve(request{target: "/git/x", basic: "wrong", remote: remote, header: forged}); w.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d", i+1, w.Code)
		}
	}
	if w := e.serve(request{target: "/git/x", basic: "wrong", remote: "[2001:db8:1:2::ffff]:443"}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("same /64 over the limit = %d", w.Code)
	}
	if w := e.serve(request{target: "/git/x", basic: "wrong", remote: "[2001:db8:1:3::1]:443"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("another /64 = %d", w.Code)
	}

	// The global bucket limits failures spread over many addresses, and
	// the table of addresses stays bounded.
	c := clock.NewFake(t0)
	l := newLimiter(c)
	for i := range globalLimit {
		if over, _ := l.record(fmt.Sprintf("10.0.%d.%d", i/250, i%250)); over {
			t.Fatalf("failure %d was over the limit", i+1)
		}
	}
	if over, retry := l.record("10.9.9.9"); !over || retry != limiterWindow {
		t.Fatalf("failure past the global limit: over=%v retry=%v", over, retry)
	}
	c.Advance(limiterWindow)
	if over, _ := l.record("10.9.9.9"); over {
		t.Fatal("still over the limit in a new window")
	}
	for i := range maxTrackedAddrs + 50 {
		l.record(fmt.Sprintf("a%d", i))
	}
	if len(l.addrs) > maxTrackedAddrs {
		t.Fatalf("limiter tracks %d addresses", len(l.addrs))
	}
	c.Advance(limiterWindow)
	l.record("fresh")
	if len(l.addrs) != 1 {
		t.Fatalf("expired windows were not pruned: %d left", len(l.addrs))
	}
	c.Set(t0) // the clock stepping back must not wedge a window
	if over, _ := l.record("fresh"); over || l.addrs["fresh"].n != 1 {
		t.Fatal("a window survived the clock going backwards")
	}
}

// However many sign-ins fail at the provider, from one address or many, the
// next valid one goes through: a login-state cookie is free, so a counter
// of such failures that refused callbacks would be a lock-out switch for
// anyone who can reach the port.
func TestFailedExchangesNeverRefuseAValidSignIn(t *testing.T) {
	e := newEnv(t, testPublicURL)
	e.idp.SetFaults(fakeoidc.Faults{TokenError: true})
	for i := range 500 {
		login, idpURL := e.begin("")
		if w := e.get(e.approve(idpURL), login); w.Code != http.StatusBadGateway {
			t.Fatalf("failed exchange %d = %d", i+1, w.Code)
		}
	}
	for i := range 50 {
		if w := e.get(CallbackPath + "?code=x&state=x"); w.Code != http.StatusBadRequest {
			t.Fatalf("cheap failure %d = %d", i+1, w.Code)
		}
	}
	e.idp.SetFaults(fakeoidc.Faults{})
	if w := e.attempt("/after"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/after" {
		t.Fatalf("a valid sign-in after 550 failed ones: %d %s", w.Code, w.Body)
	}
	if len(e.auth.exchangeSlots) != 0 {
		t.Fatalf("%d exchange slots still held", len(e.auth.exchangeSlots))
	}
}

// The provider sees at most maxConcurrentExchanges token requests at once:
// a callback beyond that waits for a slot, and gives up without calling
// the provider when its client goes away.
func TestExchangeSlotsBoundTheProvider(t *testing.T) {
	e := newEnv(t, testPublicURL)
	for range maxConcurrentExchanges {
		e.auth.exchangeSlots <- struct{}{}
	}
	login, idpURL := e.begin("")
	cb := e.approve(idpURL)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	w := e.serve(request{target: cb, cookies: []*http.Cookie{login}, ctx: gone})
	if e.idp.TokenHits() != 0 || cookie(w, e.auth.cookieName(sessionCookie)) != nil {
		t.Fatalf("a callback without a slot reached the provider: %d hits", e.idp.TokenHits())
	}

	login, idpURL = e.begin("")
	cb = e.approve(idpURL)
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- e.get(cb, login) }()
	select {
	case w := <-done:
		t.Fatalf("a callback ran with every slot taken: %d", w.Code)
	default:
	}
	<-e.auth.exchangeSlots // one exchange finishes
	if w := <-done; w.Code != http.StatusSeeOther || e.idp.TokenHits() != 1 {
		t.Fatalf("the waiting callback: %d, %d hits", w.Code, e.idp.TokenHits())
	}
	if len(e.auth.exchangeSlots) != maxConcurrentExchanges-1 {
		t.Fatalf("slots held = %d", len(e.auth.exchangeSlots))
	}
}

func TestNewRefusesIncompleteOptions(t *testing.T) {
	good := Options{PublicURL: testPublicURL + "/", Issuer: "https://idp.example", ClientID: "c", ClientSecret: "s", Key: testKey()}
	a, err := New(good)
	if err != nil {
		t.Fatal(err)
	}
	if a.origin != testPublicURL || !a.secure {
		t.Fatalf("origin %q, secure %v", a.origin, a.secure)
	}
	for name, mutate := range map[string]func(*Options){
		"no public URL":         func(o *Options) { o.PublicURL = "" },
		"relative public URL":   func(o *Options) { o.PublicURL = "/mirror" },
		"ftp public URL":        func(o *Options) { o.PublicURL = "ftp://mirror.example" },
		"public URL with path":  func(o *Options) { o.PublicURL = "https://mirror.example/git" },
		"public URL with query": func(o *Options) { o.PublicURL = "https://mirror.example?x=1" },
		"public URL with user":  func(o *Options) { o.PublicURL = "https://u:p@mirror.example" },
		"no issuer":             func(o *Options) { o.Issuer = "" },
		"bad issuer":            func(o *Options) { o.Issuer = "idp.example" },
		"no client ID":          func(o *Options) { o.ClientID = "" },
		"no secret or key":      func(o *Options) { o.ClientSecret = "" },
		"secret and key":        func(o *Options) { o.ClientKey = &ClientKey{} },
		"no key":                func(o *Options) { o.Key = nil },
		"short key":             func(o *Options) { o.Key = make([]byte, minKeyLen-1) },
	} {
		opts := good
		mutate(&opts)
		if _, err := New(opts); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
	// The key is copied: the caller's slice changing later changes nothing.
	key := testKey()
	a, err = New(Options{PublicURL: testPublicURL, Issuer: "http://127.0.0.1:1", ClientID: "c", ClientSecret: "s", Key: key})
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := a.mintCredential("user-1")
	if err != nil {
		t.Fatal(err)
	}
	key[0] ^= 0xff
	if _, err := a.parseCredential(token); err != nil {
		t.Fatalf("credential stopped verifying after the caller's key changed: %v", err)
	}
	// An unreachable issuer fails discovery, not construction.
	if err := a.Discover(t.Context()); err == nil {
		t.Fatal("Discover succeeded without a provider")
	}
}

func TestReadSecretFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := os.WriteFile(path, []byte("  s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSecretFile(path); err != nil || got != "s3cret" {
		t.Fatalf("ReadSecretFile = %q, %v", got, err)
	}
	if err := os.WriteFile(path, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecretFile(path); err == nil {
		t.Fatal("an empty secret file was accepted")
	}
	if _, err := ReadSecretFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("a missing secret file was accepted")
	}
}

func TestDisplayName(t *testing.T) {
	for _, tt := range []struct {
		in   []string
		want string
	}{
		{[]string{"Ada", "ada", "a@x", "sub"}, "Ada"},
		{[]string{"", "ada", "a@x", "sub"}, "ada"},
		{[]string{" \t", "", "a@x", "sub"}, "a@x"},
		{[]string{"", "", "", "sub"}, "sub"},
		{[]string{"A\x00d\na\x7f"}, "Ada"},
		{[]string{strings.Repeat("é", maxNameRunes+10)}, strings.Repeat("é", maxNameRunes)},
		{nil, ""},
	} {
		if got := displayName(tt.in...); got != tt.want {
			t.Errorf("displayName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	// An empty or oversized subject from the provider is refused.
	e := newEnv(t, testPublicURL)
	for _, sub := range []string{"", strings.Repeat("s", maxSubjectLen+1)} {
		u := fakeUser("x")
		u.Subject = sub
		e.idp.SetUser(u)
		if w := e.attempt(""); w.Code != http.StatusUnauthorized {
			t.Errorf("subject of %d bytes: callback = %d", len(sub), w.Code)
		}
	}
}
