package auth

import (
	"bytes"
	"strings"
	"testing"
)

const b64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// respell returns another base64url spelling of the same bytes: the last
// character of a 43-character MAC carries two unused bits, which a lenient
// decoder ignores.
func respell(t *testing.T, token string) string {
	t.Helper()
	last := token[len(token)-1]
	i := strings.IndexByte(b64Alphabet, last)
	if i < 0 || i%4 != 0 {
		t.Fatalf("unexpected final character %q", last)
	}
	other := token[:len(token)-1] + string(b64Alphabet[i+1])
	_, mac, _ := strings.Cut(token, ".")
	_, otherMAC, _ := strings.Cut(other, ".")
	a, errA := b64.DecodeString(mac)
	b, errB := b64.DecodeString(otherMAC)
	if errA != nil || errB != nil || !bytes.Equal(a, b) || other == token {
		t.Fatalf("the respelled MAC does not decode to the same bytes: %v %v", errA, errB)
	}
	return other
}

// A token has exactly one valid spelling. Without that, anyone holding a
// token could mint others that verify, and "this exact value was revoked or
// logged" would mean nothing.
func TestTokensHaveOneSpelling(t *testing.T) {
	e := newEnv(t, testPublicURL)
	session := e.signIn()
	cred := e.mint(session)

	if _, err := e.auth.parseCredential(cred); err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.parseCredential(respell(t, cred)); err == nil {
		t.Error("a clone credential with a non-canonical MAC was accepted")
	}
	if _, err := e.auth.parseSession(session.Value); err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.parseSession(respell(t, session.Value)); err == nil {
		t.Error("a session with a non-canonical MAC was accepted")
	}
	// Padding is another spelling.
	for _, padded := range []string{cred + "=", strings.Replace(cred, ".", "=.", 1)} {
		if _, err := e.auth.parseCredential(padded); err == nil {
			t.Errorf("a padded credential was accepted: %q", padded[len(padded)-6:])
		}
	}
}
