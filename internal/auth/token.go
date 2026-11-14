package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// purpose separates the MAC domains. Every token is authenticated as
// HMAC-SHA256(key, "ghmirror/v1/" + purpose + NUL + payload), so a token
// minted for one purpose never verifies for another: a session cookie cannot
// be replayed as a clone credential or a login-state cookie, or the reverse.
type purpose string

const (
	purposeSession        purpose = "session"
	purposeLoginState     purpose = "login-state"
	purposeCredential     purpose = "clone-credential" //nolint:gosec // G101: a MAC domain label
	purposeCSRFLogout     purpose = "csrf/logout"
	purposeCSRFCredential purpose = "csrf/credential" //nolint:gosec // G101: a MAC domain label
)

const (
	macDomain = "ghmirror/v1/"
	// credentialPrefix makes a clone credential recognisable (to people and
	// to secret scanners).
	credentialPrefix = "ghm_"
	// maxTokenLen bounds what is decoded at all.
	maxTokenLen = 4096

	sessionTTL    = 12 * time.Hour
	loginStateTTL = 10 * time.Minute
	credentialTTL = 24 * time.Hour

	maxSubjectLen = 255
	maxNameRunes  = 128
)

var (
	errMalformed = errors.New("auth: malformed token")
	errBadMAC    = errors.New("auth: token signature does not verify")
	errExpired   = errors.New("auth: token expired")
)

var b64 = base64.RawURLEncoding

// signer mints and verifies the tokens of every purpose with one key.
type signer struct {
	key []byte
}

func (s signer) mac(p purpose, payload []byte) []byte {
	h := hmac.New(sha256.New, s.key)
	h.Write([]byte(macDomain))
	h.Write([]byte(p))
	h.Write([]byte{0})
	h.Write(payload)
	return h.Sum(nil)
}

// seal encodes v as base64url(JSON) + "." + base64url(MAC).
func (s signer) seal(p purpose, v any) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("auth: encode %s token: %w", p, err)
	}
	return b64.EncodeToString(payload) + "." + b64.EncodeToString(s.mac(p, payload)), nil
}

// decodeCanonical decodes unpadded base64url and accepts only the one
// spelling Encode produces, so a token has exactly one valid wire form.
func decodeCanonical(s string) ([]byte, bool) {
	data, err := b64.DecodeString(s)
	if err != nil || b64.EncodeToString(data) != s {
		return nil, false
	}
	return data, true
}

// open verifies a sealed token for the purpose and decodes it into v. The
// payload is parsed only after its MAC verified, in constant time.
func (s signer) open(p purpose, token string, v any) error {
	if len(token) > maxTokenLen {
		return errMalformed
	}
	payloadText, macText, ok := strings.Cut(token, ".")
	if !ok || payloadText == "" {
		return errMalformed
	}
	payload, ok := decodeCanonical(payloadText)
	if !ok {
		return errMalformed
	}
	mac, ok := decodeCanonical(macText)
	if !ok || len(mac) != sha256.Size {
		return errMalformed
	}
	if !hmac.Equal(mac, s.mac(p, payload)) {
		return errBadMAC
	}
	if err := json.Unmarshal(payload, v); err != nil {
		return errMalformed
	}
	return nil
}

// csrf derives the token that a form of the given session must carry.
func (s signer) csrf(p purpose, sessionCookie string) string {
	return b64.EncodeToString(s.mac(p, []byte(sessionCookie)))
}

// checkCSRF compares in constant time.
func (s signer) checkCSRF(p purpose, sessionCookie, token string) bool {
	return hmac.Equal([]byte(s.csrf(p, sessionCookie)), []byte(token))
}

// session is the payload of the session cookie.
type session struct {
	Subject string `json:"sub"`
	Name    string `json:"name"`
	Expires int64  `json:"exp"`
}

// loginState is the payload of the short-lived cookie that carries one
// sign-in attempt from /auth/login to /auth/callback.
type loginState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	ReturnTo string `json:"return_to"`
	Expires  int64  `json:"exp"`
}

// credential is the payload of a clone credential.
type credential struct {
	Subject string `json:"sub"`
	Expires int64  `json:"exp"`
}

func expired(exp int64, now time.Time) bool { return now.Unix() >= exp }

func validSubject(sub string) bool { return sub != "" && len(sub) <= maxSubjectLen }

func (a *Auth) parseSession(value string) (session, error) {
	var s session
	if err := a.signer.open(purposeSession, value, &s); err != nil {
		return session{}, err
	}
	if !validSubject(s.Subject) {
		return session{}, errMalformed
	}
	if expired(s.Expires, a.clock.Now()) {
		return session{}, errExpired
	}
	return s, nil
}

func (a *Auth) parseLoginState(value string) (loginState, error) {
	var l loginState
	if err := a.signer.open(purposeLoginState, value, &l); err != nil {
		return loginState{}, err
	}
	if l.State == "" || l.Nonce == "" || l.Verifier == "" {
		return loginState{}, errMalformed
	}
	if expired(l.Expires, a.clock.Now()) {
		return loginState{}, errExpired
	}
	return l, nil
}

// mintCredential returns a clone credential for the subject and when it
// stops working.
func (a *Auth) mintCredential(subject string) (string, time.Time, error) {
	exp := a.clock.Now().Add(credentialTTL)
	token, err := a.signer.seal(purposeCredential, credential{Subject: subject, Expires: exp.Unix()})
	if err != nil {
		return "", time.Time{}, err
	}
	return credentialPrefix + token, exp, nil
}

// parseCredential verifies a clone credential: ghm_<payload>.<mac>.
func (a *Auth) parseCredential(value string) (credential, error) {
	token, ok := strings.CutPrefix(value, credentialPrefix)
	if !ok {
		return credential{}, errMalformed
	}
	var c credential
	if err := a.signer.open(purposeCredential, token, &c); err != nil {
		return credential{}, err
	}
	if !validSubject(c.Subject) {
		return credential{}, errMalformed
	}
	if expired(c.Expires, a.clock.Now()) {
		return credential{}, errExpired
	}
	return c, nil
}

// randomToken returns 32 random bytes as 43 base64url characters, which is
// also a valid PKCE code verifier.
func randomToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("auth: read random bytes: %w", err)
	}
	return b64.EncodeToString(raw), nil
}
