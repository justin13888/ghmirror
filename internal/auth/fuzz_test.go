package auth

import (
	"net/url"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/clock"
)

// fuzzAuth is an Auth that never talks to anything.
func fuzzAuth(tb testing.TB) *Auth {
	tb.Helper()
	a, err := New(Options{
		PublicURL: testPublicURL, Issuer: "https://idp.example", ClientID: "c", ClientSecret: "s",
		Key: testKey(), Clock: clock.NewFake(t0),
	})
	if err != nil {
		tb.Fatal(err)
	}
	return a
}

// Nothing but a credential this key minted is ever accepted, and no input
// makes the parser panic.
func FuzzParseCredential(f *testing.F) {
	a := fuzzAuth(f)
	minted, _, err := a.mintCredential("user-1")
	if err != nil {
		f.Fatal(err)
	}
	session, err := a.signer.seal(purposeSession, session{Subject: "user-1", Name: "Ada", Expires: t0.Unix() + 60})
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{
		minted, minted + "A", minted[:len(minted)-1], strings.ToUpper(minted), credentialPrefix + session, session,
		"", "ghm_", "ghm_.", "ghm_a.b", "ghm_e30.", "ghm_" + strings.Repeat("A", 5000), "ghm_e30.\n", "ghm_ e30 . AA",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		c, err := a.parseCredential(in)
		if err != nil {
			return
		}
		if in != minted || c.Subject != "user-1" {
			t.Fatalf("accepted a credential that was never minted: %q", in)
		}
	})
}

// The same for the two cookies.
func FuzzParseCookie(f *testing.F) {
	a := fuzzAuth(f)
	sess, err := a.signer.seal(purposeSession, session{Subject: "user-1", Name: "Ada", Expires: t0.Unix() + 60})
	if err != nil {
		f.Fatal(err)
	}
	login, err := a.signer.seal(purposeLoginState, loginState{
		State: "s", Nonce: "n", Verifier: "v", ReturnTo: "/", Expires: t0.Unix() + 60,
	})
	if err != nil {
		f.Fatal(err)
	}
	expired, err := a.signer.seal(purposeSession, session{Subject: "user-1", Expires: t0.Unix()})
	if err != nil {
		f.Fatal(err)
	}
	nobody, err := a.signer.seal(purposeSession, session{Expires: t0.Unix() + 60})
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{sess, login, expired, nobody, sess + "=", "." + sess, "", ".", "e30.e30", "a.b.c", "\x00.\xff"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		if _, err := a.parseSession(in); err == nil && in != sess {
			t.Fatalf("accepted a session that was never minted: %q", in)
		}
		if _, err := a.parseLoginState(in); err == nil && in != login {
			t.Fatalf("accepted a login state that was never minted: %q", in)
		}
	})
}

// Whatever validReturnTo accepts stays on this origin when a browser
// resolves it against the public URL.
func FuzzReturnTo(f *testing.F) {
	for _, seed := range []string{
		"/", "/a/b?c=d#e", "//evil.example", "/\\evil.example", "https://evil.example", "/a\\b", "/\t/evil.example",
		"/%2F%2Fevil.example", "/.//evil.example", "/a/../../evil", "", "a", "/?//evil", "/@evil.example", "/:80",
	} {
		f.Add(seed)
	}
	base, err := url.Parse(testPublicURL + "/some/page")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, in string) {
		if !validReturnTo(in) {
			return
		}
		if in[0] != '/' || len(in) > maxReturnTo || strings.ContainsAny(in, "\\\r\n\t\x00") || strings.HasPrefix(in, "//") {
			t.Fatalf("accepted %q", in)
		}
		ref, err := url.Parse(in)
		if err != nil {
			t.Fatalf("accepted %q, which does not parse", in)
		}
		if got := base.ResolveReference(ref); got.Scheme != base.Scheme || got.Host != base.Host || got.User != nil {
			t.Fatalf("%q resolves to another origin: %s", in, got)
		}
		if out := safeReturnTo(in); !validReturnTo(out) {
			t.Fatalf("safeReturnTo(%q) = %q, which is not valid", in, out)
		}
	})
}
