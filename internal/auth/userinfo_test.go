package auth

import (
	"net/http"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

// signedInAs signs in and returns how the session names the reader, as
// "<display name> (<subject>)".
func signedInAs(t *testing.T, e *env) string {
	t.Helper()
	session := e.signIn()
	w := e.get("/page", session)
	if w.Code != http.StatusOK {
		t.Fatalf("page with the session = %d: %s", w.Code, w.Body)
	}
	name, ok := strings.CutPrefix(w.Body.String(), "page for ")
	if !ok {
		t.Fatalf("page = %q", w.Body)
	}
	return name
}

// The display name comes from the ID token when it is there, and then the
// userinfo endpoint is not asked.
func TestDisplayNameFromTheIDToken(t *testing.T) {
	e := newEnv(t, "https://mirror.example.com")
	if got := signedInAs(t, e); got != "Ada Lovelace (user-1)" {
		t.Errorf("signed in as %q", got)
	}
	if n := e.idp.UserinfoHits(); n != 0 {
		t.Errorf("userinfo was asked %d times although the ID token names the user", n)
	}
}

// A provider that keeps profile claims out of the ID token (Zitadel, unless
// "User Info inside ID Token" is on): the name comes from userinfo.
func TestDisplayNameFromUserinfoWhenTheIDTokenHasNone(t *testing.T) {
	for _, tt := range []struct {
		user fakeoidc.User
		want string
	}{
		{fakeoidc.User{Subject: "user-1", Name: "Ada Lovelace", PreferredUsername: "ada", Email: "ada@example.com"}, "Ada Lovelace (user-1)"},
		{fakeoidc.User{Subject: "user-1", PreferredUsername: "ada", Email: "ada@example.com"}, "ada (user-1)"},
		{fakeoidc.User{Subject: "user-1", Email: "ada@example.com"}, "ada@example.com (user-1)"},
		{fakeoidc.User{Subject: "user-1"}, "user-1 (user-1)"},
	} {
		e := newEnv(t, "https://mirror.example.com")
		e.idp.SetUser(tt.user)
		e.idp.SetFaults(fakeoidc.Faults{OmitProfileClaims: true})
		if got := signedInAs(t, e); got != tt.want {
			t.Errorf("%+v: signed in as %q, want %q", tt.user, got, tt.want)
		}
		if n := e.idp.UserinfoHits(); n != 1 {
			t.Errorf("%+v: userinfo was asked %d times, want once", tt.user, n)
		}
		if logs := e.logs.String(); strings.Contains(logs, "fake-access-token") {
			t.Errorf("the access token is in the logs:\n%s", logs)
		}
	}
}

// Userinfo is for the name only: when it fails, has no endpoint, or answers
// for somebody else, the sign-in succeeds and the subject is the name.
func TestSignInSurvivesAFailingUserinfo(t *testing.T) {
	for name, faults := range map[string]fakeoidc.Faults{
		"error":         {OmitProfileClaims: true, UserinfoError: true},
		"no endpoint":   {OmitProfileClaims: true, NoUserinfoEndpoint: true},
		"other subject": {OmitProfileClaims: true, UserinfoWrongSubject: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "https://mirror.example.com")
			e.idp.SetFaults(faults)
			if got := signedInAs(t, e); got != "user-1 (user-1)" {
				t.Errorf("signed in as %q, want the subject as the name", got)
			}
			if logs := e.logs.String(); !strings.Contains(logs, "display name") || strings.Contains(logs, "fake-access-token") {
				t.Errorf("the fallback is not logged, or logs the token:\n%s", logs)
			}
		})
	}
}
