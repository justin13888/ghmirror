package auth

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

const machineAudience = "ghmirror-machines"

func withMachines(o *Options) { o.MachineAudience = machineAudience }

// machineToken issues a token this service accepts for an hour, unless
// changed.
func (e *env) machineToken(change ...func(*fakeoidc.MachineToken)) string {
	t := fakeoidc.MachineToken{Subject: "ci-bot", Audience: []string{machineAudience}, Expires: e.clock.Now().Add(time.Hour)}
	for _, c := range change {
		c(&t)
	}
	return e.idp.IssueMachineToken(t)
}

func (e *env) clone(password string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.serve(request{target: "/git/x", basic: password})
}

func (e *env) wantIntrospections(want int) {
	e.t.Helper()
	if got := e.idp.IntrospectionHits(); got != want {
		e.t.Errorf("the provider was asked %d times, want %d", got, want)
	}
}

func extra(name string, value any) func(*fakeoidc.MachineToken) {
	return func(t *fakeoidc.MachineToken) { t.Extra = map[string]any{name: value} }
}

func TestMachineTokenAcceptance(t *testing.T) {
	past := t0.Add(-time.Second).Unix()
	for _, tt := range []struct {
		name   string
		change func(*fakeoidc.MachineToken)
		who    string // accepted as, when not empty
		reason string // in the log, when refused
	}{
		{"plain", func(*fakeoidc.MachineToken) {}, "ci-bot", ""},
		{"one of several audiences", func(m *fakeoidc.MachineToken) { m.Audience = []string{"other", machineAudience} }, "ci-bot", ""},
		{"client without a subject", func(m *fakeoidc.MachineToken) {
			m.Extra = map[string]any{"sub": nil, "client_id": "ci-client"}
		}, "ci-client", ""},
		{"no issuer in the answer", extra("iss", nil), "ci-bot", ""},
		{"fractional expiry", extra("exp", float64(t0.Unix())+90.5), "ci-bot", ""},
		{"null binding", extra("cnf", []byte(nil)), "ci-bot", ""},
		{"other audience", func(m *fakeoidc.MachineToken) { m.Audience = []string{"other"} }, "", "not for the configured audience"},
		{"audience as a prefix", func(m *fakeoidc.MachineToken) { m.Audience = []string{machineAudience + "-2"} }, "", "not for the configured audience"},
		{"no audience", extra("aud", nil), "", "not for the configured audience"},
		{"other issuer", extra("iss", "https://another-issuer.example"), "", "another issuer"},
		{"no expiry", extra("exp", nil), "", "no usable expiry"},
		{"absurd expiry", extra("exp", 1e300), "", "no usable expiry"},
		{"active but expired", extra("exp", past), "", "expired"},
		{"bound to a certificate", extra("cnf", map[string]string{"x5t#S256": "x"}), "", "bound to a key"},
		{"DPoP", extra("token_type", "DPoP"), "", "bound to a key"},
		{"no subject", extra("sub", nil), "", "subject"},
		{"inactive", extra("active", false), "", "not active"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, testPublicURL, withMachines)
			token := e.machineToken(tt.change)
			w := e.clone(token)
			if tt.who != "" {
				if w.Code != http.StatusOK || w.Body.String() != "git for "+tt.who {
					t.Errorf("%d %q\n%s", w.Code, w.Body, e.logs)
				}
			} else if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != basicRealm ||
				!strings.Contains(e.logs.String(), tt.reason) || e.failures(kindCredential) != 1 {
				t.Errorf("%d %q\n%s", w.Code, w.Body, e.logs)
			}
			if strings.Contains(e.logs.String(), token) {
				t.Error("the token is in the log")
			}
		})
	}
}

// Without an audience nothing is asked; with one, what cannot be a machine
// token still stays here.
func TestPasswordsThatAreNotIntrospected(t *testing.T) {
	e := newEnv(t, testPublicURL)
	if w := e.clone(e.machineToken()); w.Code != http.StatusUnauthorized {
		t.Errorf("a machine token without an audience configured: %d", w.Code)
	}
	e.wantIntrospections(0)

	e = newEnv(t, testPublicURL, withMachines)
	cred := e.mint(e.signIn())
	if w := e.clone(cred); w.Code != http.StatusOK {
		t.Errorf("a clone credential: %d", w.Code)
	}
	e.clock.Advance(credentialTTL)
	for _, password := range []string{
		cred, credentialPrefix + "guess", "two words", "é", "a=b", strings.Repeat("a", maxMachineTokenLen+1),
	} {
		if w := e.clone(password); w.Code != http.StatusUnauthorized {
			t.Errorf("%.20q: %d", password, w.Code)
		}
	}
	e.wantIntrospections(0)
	if w := e.serve(request{target: "/page", basic: e.machineToken()}); w.Code != http.StatusFound {
		t.Errorf("a machine token on a page: %d", w.Code)
	}
}

// An accepted token is asked about again after a minute, or when it
// expires; a refused one every time.
func TestIntrospectionIsRemembered(t *testing.T) {
	e := newEnv(t, testPublicURL, withMachines)
	token := e.machineToken()
	for range 3 {
		if w := e.clone(token); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	e.wantIntrospections(1)
	e.idp.RevokeMachineToken(token)
	e.clock.Advance(introspectionTTL - time.Nanosecond)
	if w := e.clone(token); w.Code != http.StatusOK {
		t.Errorf("just under a minute: %d", w.Code)
	}
	e.clock.Advance(time.Nanosecond)
	for range 2 {
		if w := e.clone(token); w.Code != http.StatusUnauthorized {
			t.Errorf("a minute after the revocation: %d", w.Code)
		}
	}
	e.wantIntrospections(3)

	short := e.machineToken(func(m *fakeoidc.MachineToken) { m.Expires = e.clock.Now().Add(10 * time.Second) })
	if w := e.clone(short); w.Code != http.StatusOK {
		t.Fatalf("a short token: %d", w.Code)
	}
	e.clock.Advance(10 * time.Second)
	if w := e.clone(short); w.Code != http.StatusUnauthorized {
		t.Errorf("remembered past its own expiry: %d", w.Code)
	}
}

func TestRememberedTokensAreBounded(t *testing.T) {
	m := newMachineTokens("a")
	key := func(i int) (k [sha256.Size]byte) {
		binary.BigEndian.PutUint64(k[:], uint64(i)) //nolint:gosec // G115: a small count
		return k
	}
	entry := func(at time.Time) acceptedToken {
		return acceptedToken{Identity: Identity{Expires: at.Add(time.Hour)}, asked: at}
	}
	for i := range maxMachineTokens + 1 {
		m.remember(key(i), entry(t0), t0)
	}
	if _, ok := m.recall(key(maxMachineTokens), t0); ok || len(m.accepted) != maxMachineTokens {
		t.Fatalf("%d entries, the last one kept: %v", len(m.accepted), ok)
	}
	if _, ok := m.recall(key(0), t0.Add(-time.Second)); ok {
		t.Error("an answer from the future is used")
	}
	later := t0.Add(introspectionTTL)
	m.remember(key(maxMachineTokens), entry(later), later)
	if _, ok := m.recall(key(maxMachineTokens), later); !ok || len(m.accepted) != 1 {
		t.Fatalf("stale entries were not dropped: %d left", len(m.accepted))
	}
}

// While the provider gives no usable answer a token is refused with 503,
// which keeps git from forgetting it, unless it was accepted just before.
func TestNoAnswerAboutAMachineToken(t *testing.T) {
	const quoted = "secret-in-the-answer"
	for name, faults := range map[string]fakeoidc.IntrospectionFaults{
		"server error":      {Status: http.StatusInternalServerError},
		"client refused":    {Status: http.StatusUnauthorized},
		"redirect":          {Status: http.StatusTemporaryRedirect},
		"not JSON":          {Body: quoted},
		"no active":         {Body: `{"sub":"` + quoted + `"}`},
		"wrong types":       {Body: `{"active":"` + quoted + `"}`},
		"endless":           {Body: `{"active":true,"x":"` + strings.Repeat("a", maxIntrospectionAnswer) + `"}`},
		"no endpoint":       {Missing: true},
		"no usable methods": {Methods: []string{"tls_client_auth"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, testPublicURL, withMachines)
			e.idp.SetIntrospectionFaults(faults)
			for range perAddrLimit + 1 {
				w := e.clone(e.machineToken())
				if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || w.Header().Get("WWW-Authenticate") != "" {
					t.Fatalf("%d %v", w.Code, w.Header())
				}
			}
			if e.failures(kindCredential) != 0 || !strings.Contains(e.logs.String(), "machine token not checked") || strings.Contains(e.logs.String(), quoted) {
				t.Errorf("failures %v, log:\n%.2000s", e.failures(kindCredential), e.logs)
			}
		})
	}

	e := newEnv(t, testPublicURL, withMachines)
	known, cred := e.machineToken(), e.mint(e.signIn())
	if w := e.clone(known); w.Code != http.StatusOK {
		t.Fatalf("%d", w.Code)
	}
	e.idp.SetIntrospectionFaults(fakeoidc.IntrospectionFaults{Status: http.StatusBadGateway})
	if a, b := e.clone(known).Code, e.clone(cred).Code; a != http.StatusOK || b != http.StatusOK {
		t.Errorf("in an outage a remembered token gets %d, a clone credential %d", a, b)
	}
	e.clock.Advance(introspectionTTL)
	if w := e.clone(known); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a minute into the outage: %d", w.Code)
	}
	e.idp.SetIntrospectionFaults(fakeoidc.IntrospectionFaults{})
	if w := e.clone(known); w.Code != http.StatusOK {
		t.Errorf("after the outage: %d", w.Code)
	}
}

// Discovery failing is an outage too, and is over within discoveryRetry.
func TestMachineTokenBeforeDiscovery(t *testing.T) {
	e := newEnv(t, testPublicURL, withMachines)
	e.idp.SetFaults(fakeoidc.Faults{DiscoveryError: true})
	token := e.machineToken()
	if w := e.clone(token); w.Code != http.StatusServiceUnavailable {
		t.Errorf("%d", w.Code)
	}
	e.idp.SetFaults(fakeoidc.Faults{})
	e.clock.Advance(discoveryRetry)
	if w := e.clone(token); w.Code != http.StatusOK {
		t.Errorf("%d", w.Code)
	}
}

// This service proves itself the way the provider lists, with the secret or
// with the client key.
func TestIntrospectionClientAuthentication(t *testing.T) {
	for _, methods := range [][]string{nil, {authBasic}, {authPost}} {
		e := newEnv(t, testPublicURL, withMachines)
		e.idp.SetIntrospectionFaults(fakeoidc.IntrospectionFaults{Methods: methods})
		if w := e.clone(e.machineToken()); w.Code != http.StatusOK {
			t.Errorf("%v: %d\n%s", methods, w.Code, e.logs)
		}
	}
	e := newStrictEnv(t, testPublicURL)
	e.auth.machine = newMachineTokens(machineAudience)
	for range 2 { // two assertions, each good once
		if w := e.clone(e.machineToken()); w.Code != http.StatusOK {
			t.Errorf("with a client key: %d\n%s", w.Code, e.logs)
		}
	}
}

// A provider can hold a client to one method without its metadata saying so.
// The one that worked is tried first from then on.
func TestIntrospectionFindsTheRegisteredMethod(t *testing.T) {
	for name, listed := range map[string][]string{"both listed": {authBasic, authPost}, "none listed": nil} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, testPublicURL, withMachines)
			for _, step := range []struct {
				registered string
				asked      int // in total, after one more clone
			}{{authPost, 2}, {authPost, 3}, {authBasic, 5}, {authBasic, 6}} {
				e.idp.SetIntrospectionFaults(fakeoidc.IntrospectionFaults{Methods: listed, Registered: step.registered})
				if w := e.clone(e.machineToken()); w.Code != http.StatusOK {
					t.Errorf("%s: %d\n%s", step.registered, w.Code, e.logs)
				}
				e.wantIntrospections(step.asked)
			}
		})
	}
	for name, tt := range map[string]struct {
		faults fakeoidc.IntrospectionFaults
		asked  int
	}{
		"not listed":        {fakeoidc.IntrospectionFaults{Methods: []string{authBasic}, Registered: authPost}, 1},
		"refused both ways": {fakeoidc.IntrospectionFaults{Status: http.StatusUnauthorized}, 2},
		"an outage":         {fakeoidc.IntrospectionFaults{Status: http.StatusBadGateway}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, testPublicURL, withMachines)
			e.idp.SetIntrospectionFaults(tt.faults)
			if w := e.clone(e.machineToken()); w.Code != http.StatusServiceUnavailable {
				t.Errorf("%d", w.Code)
			}
			e.wantIntrospections(tt.asked)
		})
	}
}

func TestDiscoverChecksIntrospection(t *testing.T) {
	for name, faults := range map[string]fakeoidc.IntrospectionFaults{
		"no endpoint": {Missing: true}, "no usable method": {Methods: []string{authKey}},
	} {
		e := newEnv(t, testPublicURL, withMachines)
		e.idp.SetIntrospectionFaults(faults)
		if err := e.auth.Discover(t.Context()); !errors.Is(err, ErrNoIntrospection) {
			t.Errorf("%s: %v", name, err)
		}
		if w := e.attempt(""); w.Code != http.StatusSeeOther {
			t.Errorf("%s: a sign-in, which does not need it: %d", name, w.Code)
		}
		without := newEnv(t, testPublicURL)
		without.idp.SetIntrospectionFaults(faults)
		if err := without.auth.Discover(t.Context()); err != nil {
			t.Errorf("%s, machine tokens off: %v", name, err)
		}
	}
}

// The provider gets a bounded number of questions at once. Clones that
// waited for the same token share its answer.
func TestIntrospectionSlots(t *testing.T) {
	e := newEnv(t, testPublicURL, withMachines)
	slots := e.auth.machine.slots
	for range maxIntrospections {
		slots <- struct{}{}
	}
	token := e.machineToken()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if w := e.serve(request{target: "/git/x", basic: token, ctx: gone}); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a client that hung up while waiting: %d", w.Code)
	}
	if strings.Contains(e.logs.String(), "machine token not checked") {
		t.Error("a client that hung up is logged as an outage")
	}
	e.wantIntrospections(0)
	const clones = 8
	done := make(chan int, clones)
	for range clones {
		go func() { done <- e.clone(token).Code }()
	}
	select {
	case code := <-done:
		t.Fatalf("answered %d with every slot taken", code)
	default:
	}
	<-slots // one question at a time from here
	for range clones {
		if code := <-done; code != http.StatusOK {
			t.Errorf("a clone that waited: %d", code)
		}
	}
	e.wantIntrospections(1)
	if len(slots) != maxIntrospections-1 {
		t.Errorf("%d slots held", len(slots))
	}
}
