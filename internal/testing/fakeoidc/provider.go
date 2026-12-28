// Package fakeoidc is an in-process OpenID Connect provider for tests:
// discovery, an authorization endpoint that approves a configurable user
// without asking, a token endpoint that enforces PKCE (and a client secret
// when one is set), a JWKS and RS256 ID tokens. With RequireClientKey it
// enforces FAPI 2.0 instead (strict.go). Faults make it misbehave in
// the ways a relying party must survive.
package fakeoidc

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// DefaultClientID is the client every new Provider knows.
const DefaultClientID = "ghmirror-test"

// DefaultClientSecret is the secret ClientSecretFile demands.
const DefaultClientSecret = "fakeoidc-client-secret" //nolint:gosec // G101: a fixture

// User is who the provider signs in.
type User struct {
	Subject           string
	Name              string
	PreferredUsername string
	Email             string
}

// Faults are the ways the provider can be made to misbehave. The zero value
// is a well-behaved provider.
type Faults struct {
	// WrongNonce puts a different nonce in the ID token.
	WrongNonce bool
	// WrongAudience issues the ID token for another client.
	WrongAudience bool
	// WrongIssuer names another issuer in the ID token.
	WrongIssuer bool
	// Expired issues an ID token that expired an hour ago.
	Expired bool
	// BadSignature corrupts the ID token's signature.
	BadSignature bool
	// TamperState changes the state on the redirect back to the client.
	TamperState bool
	// OmitIDToken leaves id_token out of the token response.
	OmitIDToken bool
	// DenyAuthorize redirects back with error=access_denied.
	DenyAuthorize bool
	// TokenError makes the token endpoint answer 500.
	TokenError bool
	// DiscoveryError makes the discovery document answer 500.
	DiscoveryError bool
	// OmitProfileClaims leaves name, preferred_username and email out of
	// the ID token, as Zitadel does by default; userinfo still has them.
	OmitProfileClaims bool
	// UserinfoError makes the userinfo endpoint answer 500.
	UserinfoError bool
	// UserinfoWrongSubject makes userinfo describe another user.
	UserinfoWrongSubject bool
	// NoUserinfoEndpoint leaves userinfo_endpoint out of discovery.
	NoUserinfoEndpoint bool

	// The rest apply with RequireClientKey only.

	// OtherAlgorithms lists only ES256 in the metadata.
	OtherAlgorithms bool
	// OmitResponseIssuer leaves iss out of the redirect to the client, and
	// WrongResponseIssuer names another provider there.
	OmitResponseIssuer  bool
	WrongResponseIssuer bool
	// DemandNonce refuses DPoP proofs without the provider's nonce.
	DemandNonce bool
	// BearerToken says that the access token is not bound to the key.
	BearerToken bool
}

type grant struct {
	challenge   string
	redirectURI string
	nonce       string
}

// Provider is a running fake identity provider.
type Provider struct {
	// URL is the issuer.
	URL string
	// ClientID is the only client the provider knows.
	ClientID string

	srv *httptest.Server

	mu           sync.Mutex
	clientSecret string
	user         User
	faults       Faults
	now          func() time.Time
	codes        map[string]grant
	tokenHits    int
	userinfoHits int
	pushHits     int
	strict       *strict // nil unless RequireClientKey was called
}

// New starts a provider that signs in a default user and demands no client
// secret. It is shut down when the test ends.
func New(tb testing.TB) *Provider {
	tb.Helper()
	p := &Provider{
		ClientID: DefaultClientID,
		user:     User{Subject: "user-1", Name: "Ada Lovelace", PreferredUsername: "ada", Email: "ada@example.com"},
		now:      time.Now,
		codes:    map[string]grant{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("/authorize", p.authorize)
	mux.HandleFunc("/par", p.push)
	mux.HandleFunc("/token", p.token)
	mux.HandleFunc("/keys", p.keys)
	mux.HandleFunc("/userinfo", p.userinfo)
	p.srv = httptest.NewServer(mux)
	p.URL = p.srv.URL
	tb.Cleanup(p.srv.Close)
	return p
}

// SetClientSecret makes the token endpoint demand the secret (HTTP Basic
// or form); "" makes the client public again.
func (p *Provider) SetClientSecret(secret string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clientSecret = secret
}

// SetUser changes who is signed in.
func (p *Provider) SetUser(u User) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.user = u
}

// SetFaults replaces the active faults.
func (p *Provider) SetFaults(f Faults) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.faults = f
}

// SetNow injects the clock ID tokens are stamped with.
func (p *Provider) SetNow(now func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.now = now
}

// TokenHits is how many requests reached the token endpoint.
func (p *Provider) TokenHits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tokenHits
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	p.mu.Lock()
	faults, strict := p.faults, p.strict
	p.mu.Unlock()
	if faults.DiscoveryError {
		http.Error(w, "discovery is down", http.StatusInternalServerError)
		return
	}
	doc := map[string]any{
		"issuer":                                p.URL,
		"authorization_endpoint":                p.URL + "/authorize",
		"token_endpoint":                        p.URL + "/token",
		"jwks_uri":                              p.URL + "/keys",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	}
	if !faults.NoUserinfoEndpoint {
		doc["userinfo_endpoint"] = p.URL + "/userinfo"
	}
	if strict != nil {
		strict.describe(doc, p.URL, faults)
	}
	writeJSON(w, http.StatusOK, doc)
}

// accessToken is the only access token the provider issues.
const accessToken = "fake-access-token"

// UserinfoHits is how many requests reached the userinfo endpoint.
func (p *Provider) UserinfoHits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.userinfoHits
}

func (p *Provider) userinfo(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.userinfoHits++
	faults, user, strict := p.faults, p.user, p.strict != nil
	p.mu.Unlock()
	if faults.UserinfoError {
		http.Error(w, "userinfo is down", http.StatusInternalServerError)
		return
	}
	if strict {
		if !p.checkTokenUse(w, r) {
			return
		}
	} else if r.Header.Get("Authorization") != "Bearer "+accessToken {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	if faults.UserinfoWrongSubject {
		user.Subject = "somebody-else"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sub": user.Subject, "name": user.Name, "preferred_username": user.PreferredUsername, "email": user.Email,
	})
}

func (p *Provider) keys(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, jwks())
}

// authorize approves the configured user at once and redirects back with a
// single-use code.
func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q, err := p.pushedRequest(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	redirect, err := url.Parse(q.Get("redirect_uri"))
	switch {
	case err != nil || !redirect.IsAbs():
		http.Error(w, "redirect_uri missing or invalid", http.StatusBadRequest)
		return
	case q.Get("response_type") != "code":
		http.Error(w, "response_type must be code", http.StatusBadRequest)
		return
	case q.Get("client_id") != p.ClientID:
		http.Error(w, "unknown client_id", http.StatusBadRequest)
		return
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		http.Error(w, "PKCE with S256 is required", http.StatusBadRequest)
		return
	case !strings.Contains(" "+q.Get("scope")+" ", " openid "):
		http.Error(w, "scope must include openid", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	faults, strict := p.faults, p.strict != nil
	p.mu.Unlock()

	out := url.Values{}
	if strict && !faults.OmitResponseIssuer {
		out.Set("iss", p.URL)
		if faults.WrongResponseIssuer {
			out.Set("iss", "https://another-issuer.example")
		}
	}
	state := q.Get("state")
	if faults.TamperState {
		state += "-tampered"
	}
	out.Set("state", state)
	if faults.DenyAuthorize {
		out.Set("error", "access_denied")
		out.Set("error_description", "<script>alert('denied')</script>")
	} else {
		code := randomHex()
		p.mu.Lock()
		p.codes[code] = grant{
			challenge:   q.Get("code_challenge"),
			redirectURI: q.Get("redirect_uri"),
			nonce:       q.Get("nonce"),
		}
		p.mu.Unlock()
		out.Set("code", code)
	}
	redirect.RawQuery = out.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound) //nolint:gosec // G710: a test fake redirecting to its client
}

// clientAuth reads the client credentials from HTTP Basic or the form.
func clientAuth(r *http.Request) (id, secret string) {
	if user, pass, ok := r.BasicAuth(); ok {
		// RFC 6749 section 2.3.1: both are form-encoded inside Basic.
		if u, err := url.QueryUnescape(user); err == nil {
			user = u
		}
		if s, err := url.QueryUnescape(pass); err == nil {
			pass = s
		}
		return user, pass
	}
	return r.PostFormValue("client_id"), r.PostFormValue("client_secret")
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.tokenHits++
	faults, secret, user, now, strict := p.faults, p.clientSecret, p.user, p.now(), p.strict != nil
	p.mu.Unlock()
	if faults.TokenError {
		http.Error(w, "token endpoint is down", http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodPost || r.PostFormValue("grant_type") != "authorization_code" {
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	if strict {
		if !p.checkTokenRequest(w, r) {
			return
		}
	} else if id, got := clientAuth(r); id != p.ClientID || (secret != "" && subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1) {
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	code := r.PostFormValue("code")
	p.mu.Lock()
	g, ok := p.codes[code]
	delete(p.codes, code) // single use, whatever happens next
	p.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !ok || g.redirectURI != r.PostFormValue("redirect_uri") ||
		base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		oauthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}

	claims := map[string]any{
		"iss":                p.URL,
		"sub":                user.Subject,
		"aud":                p.ClientID,
		"iat":                now.Unix(),
		"exp":                now.Add(5 * time.Minute).Unix(),
		"nonce":              g.nonce,
		"name":               user.Name,
		"preferred_username": user.PreferredUsername,
		"email":              user.Email,
	}
	if faults.OmitProfileClaims {
		delete(claims, "name")
		delete(claims, "preferred_username")
		delete(claims, "email")
	}
	if faults.WrongNonce {
		claims["nonce"] = "not-the-nonce"
	}
	if faults.WrongAudience {
		claims["aud"] = "another-client"
	}
	if faults.WrongIssuer {
		claims["iss"] = "https://another-issuer.example"
	}
	if faults.Expired {
		claims["iat"] = now.Add(-2 * time.Hour).Unix()
		claims["exp"] = now.Add(-time.Hour).Unix()
	}
	idToken, err := signJWT(claims, faults.BadSignature)
	if err != nil {
		http.Error(w, "sign ID token", http.StatusInternalServerError)
		return
	}
	resp := map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 300}
	if strict && !faults.BearerToken {
		resp["token_type"] = "DPoP"
	}
	if !faults.OmitIDToken {
		resp["id_token"] = idToken
	}
	writeJSON(w, http.StatusOK, resp)
}
