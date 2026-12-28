package server

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

const machineAudience = "ghmirror-machines"

// machineToken is a token for machineAudience that lasts longer than any
// clone credential.
func machineToken(e *env) fakeoidc.MachineToken {
	return fakeoidc.MachineToken{Subject: "ci-bot", Audience: []string{machineAudience}, Expires: e.Clock.Now().Add(30 * 24 * time.Hour)}
}

// A job clones with a token from the identity provider and nobody signing
// in, for as long as the provider vouches for the token and no longer.
func TestAcceptance_MachineToken(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.OIDCMachineAudience = machineAudience })
	token := e.idp.IssueMachineToken(machineToken(e))
	url := e.cloneURL("Acme/Widget.git", token)
	const refs = "/Acme/Widget.git/info/refs?service=git-upload-pack"
	status := func(password string) int {
		t.Helper()
		p := e.raw(http.MethodGet, refs, basic(password))
		if p.Status != http.StatusOK {
			leaks(t, "a refused token", p)
		}
		return p.Status
	}

	for _, version := range []string{"0", "2"} {
		dir := filepath.Join(t.TempDir(), "clone.git")
		e.mustGit("", version, "clone", "--quiet", "--bare", url, dir)
		if got := e.mustGit(dir, version, "rev-parse", "main"); got != e.tip {
			t.Fatalf("protocol %s cloned %s, want %s", version, got, e.tip)
		}
	}
	// It outlives a clone credential, and opens nothing but git.
	cred := e.signIn().mint()
	e.Clock.Advance(24 * time.Hour)
	if got := status(cred); got != http.StatusUnauthorized {
		t.Errorf("a clone credential after 24 hours: %d", got)
	}
	e.mustGit("", "2", "ls-remote", url)
	refusedPage(t, "a machine token on a page", http.MethodGet, e.raw(http.MethodGet, "/Acme/Widget", basic(token)), false)
	if p := e.raw(http.MethodGet, "/Acme/Widget.git/info/refs?service=git-receive-pack", basic(token)); p.Status != http.StatusForbidden {
		t.Errorf("a push with a machine token: %d", p.Status)
	}

	other, short := machineToken(e), machineToken(e)
	other.Audience = []string{"another-service"}
	short.Expires = e.Clock.Now().Add(time.Second)
	expiring := e.idp.IssueMachineToken(short)
	if got := status(expiring); got != http.StatusOK {
		t.Errorf("a token in its last second: %d", got)
	}
	e.Clock.Advance(time.Second)
	for name, password := range map[string]string{
		"unknown": "guess", "for another service": e.idp.IssueMachineToken(other), "expired": expiring,
	} {
		if got := status(password); got != http.StatusUnauthorized {
			t.Errorf("a token that is %s: %d", name, got)
		}
	}

	// The provider goes away: what it said counts for a minute.
	if got := status(token); got != http.StatusOK {
		t.Fatalf("before the outage: %d", got)
	}
	e.idp.SetIntrospectionFaults(fakeoidc.IntrospectionFaults{Status: http.StatusBadGateway})
	if got := status(token); got != http.StatusOK {
		t.Errorf("at the start of the outage: %d", got)
	}
	if got := status(e.idp.IssueMachineToken(machineToken(e))); got != http.StatusServiceUnavailable {
		t.Errorf("a new token in the outage: %d", got)
	}
	e.Clock.Advance(time.Minute)
	if got := status(token); got != http.StatusServiceUnavailable {
		t.Errorf("a minute into the outage: %d", got)
	}
	e.idp.SetIntrospectionFaults(fakeoidc.IntrospectionFaults{})
	if got := status(token); got != http.StatusOK {
		t.Errorf("after the outage: %d", got)
	}

	e.idp.RevokeMachineToken(token)
	e.Clock.Advance(time.Minute)
	if got := status(token); got != http.StatusUnauthorized {
		t.Errorf("a minute after its revocation: %d", got)
	}
	if strings.Contains(e.logs.String(), token) {
		t.Error("the token is in the log")
	}
}
