package auth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

// With a client key a sign-in works at a provider that refuses everything
// FAPI 2.0 forbids, and the browser sees only a reference to the request.
func TestAcceptance_StrictProvider(t *testing.T) {
	e := newStrictEnv(t, testPublicURL)
	login, idpURL := e.begin("/wanted")
	target, err := url.Parse(idpURL)
	if err != nil {
		t.Fatal(err)
	}
	q := target.Query()
	if len(q) != 2 || q.Get("client_id") != e.idp.ClientID || q.Get("request_uri") == "" {
		t.Fatalf("the browser carries %v, want client_id and request_uri only", q)
	}
	w := e.get(e.approve(idpURL), login)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/wanted" || cookie(w, e.auth.cookieName(sessionCookie)) == nil {
		t.Fatalf("callback = %d: %s\n%s", w.Code, w.Body, e.logs.String())
	}
	if e.idp.PushHits() != 1 || e.idp.TokenHits() != 1 {
		t.Fatalf("pushed %d times, redeemed %d times, want once each", e.idp.PushHits(), e.idp.TokenHits())
	}
}

// Neither a client secret nor a key the provider does not know gets a
// sign-in started or finished there.
func TestStrictProviderRefusesAnotherClient(t *testing.T) {
	e := newEnv(t, testPublicURL)
	_, registered := newKeyPair(t)
	e.idp.RequireClientKey(registered)
	_, idpURL := e.begin("")
	resp, err := http.Get(idpURL) //nolint:gosec,bodyclose // G107: the fake provider; readAll closes it
	if err != nil {
		t.Fatal(err)
	}
	if body := readAll(t, resp); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a request that was not pushed: %d %s", resp.StatusCode, body)
	}

	e = newStrictEnv(t, testPublicURL)
	e.idp.RequireClientKey(registered)
	w := e.get(LoginPath)
	if w.Code != http.StatusBadGateway || cookie(w, e.auth.cookieName(loginCookie)) != nil {
		t.Fatalf("login with an unregistered key = %d", w.Code)
	}
	if !strings.Contains(e.logs.String(), "401 Unauthorized, invalid_client") {
		t.Errorf("the log does not say why:\n%s", e.logs.String())
	}
}

func newKeyPair(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return private, public
}

// The name comes from userinfo with a proof for the bound token, and a
// demanded nonce costs one more request each time, no more.
func TestStrictUserinfoAndNonces(t *testing.T) {
	for _, tt := range []struct {
		name            string
		faults          fakeoidc.Faults
		token, userinfo int
	}{
		{"no nonce", fakeoidc.Faults{OmitProfileClaims: true}, 1, 1},
		{"nonce demanded", fakeoidc.Faults{OmitProfileClaims: true, DemandNonce: true}, 2, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newStrictEnv(t, testPublicURL)
			e.idp.SetFaults(tt.faults)
			if got := signedInAs(t, e); got != "Ada Lovelace (user-1)" {
				t.Errorf("signed in as %q:\n%s", got, e.logs.String())
			}
			if e.idp.TokenHits() != tt.token || e.idp.UserinfoHits() != tt.userinfo {
				t.Errorf("token requests %d, userinfo requests %d, want %d and %d",
					e.idp.TokenHits(), e.idp.UserinfoHits(), tt.token, tt.userinfo)
			}
		})
	}
}

// A provider that asks for another nonce every time is not asked forever.
func TestStrictNonceIsRetriedOnce(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set(nonceHeader, strings.Repeat("n", hits))
		w.Header().Set("WWW-Authenticate", `DPoP error="use_dpop_nonce"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	key, err := newSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &prover{key: key, now: newEnv(t, testPublicURL).clock.Now, nonces: map[string]string{}}}
	resp, err := client.Get(srv.URL + "/userinfo?x=1") //nolint:bodyclose // readAll closes it
	if err != nil {
		t.Fatal(err)
	}
	_ = readAll(t, resp)
	if resp.StatusCode != http.StatusUnauthorized || hits != 2 {
		t.Fatalf("%d after %d requests, want 401 after 2", resp.StatusCode, hits)
	}
}

// What only a strict client checks ends the sign-in without a session, and
// before the code is used where the answer itself is wrong.
func TestStrictCallbackRefuses(t *testing.T) {
	for _, tt := range []struct {
		name   string
		faults fakeoidc.Faults
		status int
		hits   int
		reason string
	}{
		{"no iss", fakeoidc.Faults{OmitResponseIssuer: true}, http.StatusBadRequest, 0, "names no issuer"},
		{"another iss", fakeoidc.Faults{WrongResponseIssuer: true}, http.StatusBadRequest, 0, "names no issuer, or another"},
		{"an error without iss", fakeoidc.Faults{DenyAuthorize: true, OmitResponseIssuer: true}, http.StatusBadRequest, 0, "names no issuer"},
		{"denied", fakeoidc.Faults{DenyAuthorize: true}, http.StatusUnauthorized, 0, "access_denied"},
		{"bearer token", fakeoidc.Faults{BearerToken: true}, http.StatusUnauthorized, 1, "not bound to the DPoP key"},
		{"token endpoint down", fakeoidc.Faults{TokenError: true}, http.StatusBadGateway, 1, "token exchange failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newStrictEnv(t, testPublicURL)
			e.idp.SetFaults(tt.faults)
			w := e.attempt("")
			if w.Code != tt.status || cookie(w, e.auth.cookieName(sessionCookie)) != nil {
				t.Fatalf("callback = %d, want %d and no session: %s", w.Code, tt.status, w.Body)
			}
			if e.idp.TokenHits() != tt.hits {
				t.Errorf("token requests = %d, want %d", e.idp.TokenHits(), tt.hits)
			}
			if !strings.Contains(e.logs.String(), tt.reason) {
				t.Errorf("the log does not say %q:\n%s", tt.reason, e.logs.String())
			}
		})
	}
}

// Metadata that cannot work is its own error, at once and at a sign-in; a
// provider that does not answer is not.
func TestStrictMetadata(t *testing.T) {
	e := newStrictEnv(t, testPublicURL)
	e.idp.SetFaults(fakeoidc.Faults{OtherAlgorithms: true})
	err := e.auth.Discover(t.Context())
	if !errors.Is(err, ErrUnsupportedProvider) || !strings.Contains(err.Error(), "EdDSA in token_endpoint_auth_signing_alg_values_supported") ||
		!strings.Contains(err.Error(), "EdDSA in dpop_signing_alg_values_supported") {
		t.Errorf("Discover without EdDSA: %v", err)
	}
	if w := e.get(LoginPath); w.Code != http.StatusBadGateway {
		t.Errorf("login = %d", w.Code)
	}
	if _, err := DiscoverIssuer(t.Context(), e.idp.URL, true, nil); !errors.Is(err, ErrUnsupportedProvider) {
		t.Errorf("DiscoverIssuer without EdDSA: %v", err)
	}
	e.idp.SetFaults(fakeoidc.Faults{DiscoveryError: true})
	if err := e.auth.Discover(t.Context()); err == nil || errors.Is(err, ErrUnsupportedProvider) {
		t.Errorf("Discover at a provider that is down: %v", err)
	}
	// A provider without any of it, whose error names each thing, and one
	// with all of it.
	_, err = DiscoverIssuer(t.Context(), fakeoidc.New(t).URL, true, nil)
	if !errors.Is(err, ErrUnsupportedProvider) {
		t.Fatalf("a provider without FAPI 2.0: %v", err)
	}
	for _, want := range []string{
		"pushed_authorization_request_endpoint",
		"private_key_jwt in token_endpoint_auth_methods_supported",
		"EdDSA in token_endpoint_auth_signing_alg_values_supported",
		"EdDSA in dpop_signing_alg_values_supported",
		"authorization_response_iss_parameter_supported",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %q: %v", want, err)
		}
	}
	e.idp.SetFaults(fakeoidc.Faults{})
	if found, err := DiscoverIssuer(t.Context(), e.idp.URL, true, nil); err != nil || found.PushEndpoint != e.idp.URL+"/par" {
		t.Errorf("DiscoverIssuer = %+v, %v", found, err)
	}
}

func TestClientKeyFile(t *testing.T) {
	private, public := newKeyPair(t)
	encode := func(kind string, key any) []byte {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
	}
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key.pem")
	write := func(content []byte) {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string][]byte{
		"empty":        nil,
		"not PEM":      []byte("hunter2-not-a-key"),
		"another type": encode("EC PRIVATE KEY", private),
		"garbage":      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("hunter2")}),
		"P-256":        encode("PRIVATE KEY", other),
	} {
		write(content)
		if key, err := ReadClientKeyFile(path); err == nil || key != nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ReadClientKeyFile(path + ".missing"); err == nil {
		t.Error("a missing file was accepted")
	}

	write(encode("PRIVATE KEY", private))
	key, err := ReadClientKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var jwk map[string]string
	if err := json.Unmarshal([]byte(key.PublicJWK()), &jwk); err != nil {
		t.Fatal(err)
	}
	if jwk["x"] != b64.EncodeToString(public) || jwk["kty"] != "OKP" || jwk["crv"] != "Ed25519" || jwk["alg"] != "EdDSA" || len(jwk) != 6 {
		t.Errorf("public JWK = %v", jwk)
	}
	// The example of RFC 8037, appendices A.2 and A.3.
	x, err := b64.DecodeString("11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo")
	if err != nil {
		t.Fatal(err)
	}
	example := signingKey{append(make(ed25519.PrivateKey, 32), x...)}
	if got := example.id(); got != "kPrK_qmxVWaYVA9wwBF6Iuo3vVzz7TxHCTwXBygrS4k" {
		t.Errorf("thumbprint = %s", got)
	}
}
