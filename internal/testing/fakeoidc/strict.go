package fakeoidc

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// strict is the state of a provider that enforces FAPI 2.0. It reads the
// JWTs by itself, so that a client's mistake is not shared by its test.
type strict struct {
	client ed25519.PublicKey
	pushed map[string]url.Values // by request_uri
	used   map[string]bool       // "assertion "/"proof " + jti
	nonce  string                // the DPoP nonce demanded with Faults.DemandNonce
	bound  string                // the key the last access token is bound to
}

const (
	assertionType    = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
	requestURIPrefix = "urn:ietf:params:oauth:request_uri:"
	// skew is how far a proof's time may be off, and how much longer than a
	// minute an assertion may last.
	skew = 30 * time.Second
)

// RequireClientKey makes the provider enforce FAPI 2.0 for its client, as
// symbolon does for an app with `keys`: private_key_jwt with this key,
// pushed requests and DPoP, and nothing else.
func (p *Provider) RequireClientKey(public ed25519.PublicKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.strict = &strict{client: public, pushed: map[string]url.Values{}, used: map[string]bool{}, nonce: "nonce-0"}
}

// ClientKeyFile makes a client key, requires it, and returns the path of its
// private half in PEM.
func (p *Provider) ClientKeyFile(tb testing.TB) string {
	tb.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		tb.Fatalf("fakeoidc: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		tb.Fatalf("fakeoidc: %v", err)
	}
	p.RequireClientKey(public)
	return writeFile(tb, "client-key.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// ClientSecretFile makes the provider demand DefaultClientSecret and returns
// the path of a file that holds it.
func (p *Provider) ClientSecretFile(tb testing.TB) string {
	tb.Helper()
	p.SetClientSecret(DefaultClientSecret)
	return writeFile(tb, "client-secret", []byte(DefaultClientSecret+"\n"))
}

func writeFile(tb testing.TB, name string, content []byte) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		tb.Fatalf("fakeoidc: %v", err)
	}
	return path
}

// describe adds what a strict provider says about itself.
func (s *strict) describe(doc map[string]any, issuer string, faults Faults) {
	algorithms := []string{"EdDSA"}
	if faults.OtherAlgorithms {
		algorithms = []string{"ES256"}
	}
	doc["pushed_authorization_request_endpoint"] = issuer + "/par"
	doc["require_pushed_authorization_requests"] = true
	doc["token_endpoint_auth_methods_supported"] = []string{"private_key_jwt"}
	doc["token_endpoint_auth_signing_alg_values_supported"] = algorithms
	doc["dpop_signing_alg_values_supported"] = algorithms
	doc["authorization_response_iss_parameter_supported"] = true
}

// readJWT decodes a compact JWT and, once key has picked one from its
// header, verifies its Ed25519 signature.
func readJWT(raw string, header, claims any, key func() (ed25519.PublicKey, error)) error {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return errors.New("not a JWT")
	}
	var data [3][]byte
	for i, part := range parts {
		var err error
		if data[i], err = base64.RawURLEncoding.DecodeString(part); err != nil {
			return errors.New("not base64url")
		}
	}
	if json.Unmarshal(data[0], header) != nil || json.Unmarshal(data[1], claims) != nil {
		return errors.New("unexpected header or claims")
	}
	public, err := key()
	if err != nil {
		return err
	}
	if !ed25519.Verify(public, []byte(parts[0]+"."+parts[1]), data[2]) {
		return errors.New("wrong signature")
	}
	return nil
}

// checkClient authenticates the client by its assertion, and by nothing
// else. The caller holds p.mu.
func (p *Provider) checkClient(r *http.Request) error {
	if r.Header.Get("Authorization") != "" || r.PostFormValue("client_secret") != "" {
		return errors.New("a client secret is not accepted")
	}
	if r.PostFormValue("client_assertion_type") != assertionType {
		return errors.New("no client assertion")
	}
	var header struct {
		Alg string `json:"alg"`
	}
	var claims struct {
		Issuer   string `json:"iss"`
		Subject  string `json:"sub"`
		Audience string `json:"aud"` // a list does not decode
		ID       string `json:"jti"`
		Issued   int64  `json:"iat"`
		Expires  int64  `json:"exp"`
	}
	err := readJWT(r.PostFormValue("client_assertion"), &header, &claims, func() (ed25519.PublicKey, error) {
		if header.Alg != "EdDSA" {
			return nil, errors.New("the assertion is not signed with EdDSA")
		}
		return p.strict.client, nil
	})
	if err != nil {
		return err
	}
	now := p.now()
	issued, expires := time.Unix(claims.Issued, 0), time.Unix(claims.Expires, 0)
	switch {
	case claims.Issuer != p.ClientID || claims.Subject != p.ClientID:
		return errors.New("iss and sub must be the client")
	case r.PostFormValue("client_id") != "" && r.PostFormValue("client_id") != p.ClientID:
		return errors.New("client_id is another client")
	case claims.Audience != p.URL:
		return errors.New("aud must be the issuer")
	case !now.Before(expires) || expires.After(now.Add(time.Minute+skew)) || issued.After(now.Add(skew)):
		return errors.New("expired, too long, or from the future")
	case claims.ID == "" || p.strict.used["assertion "+claims.ID]:
		return errors.New("jti is missing or was used")
	}
	p.strict.used["assertion "+claims.ID] = true
	return nil
}

var errNonce = errors.New("use_dpop_nonce")

// checkProof verifies the request's DPoP proof, which must name the access
// token when there is one, and returns the thumbprint of its key. The caller
// holds p.mu.
func (p *Provider) checkProof(r *http.Request, token string) (string, error) {
	sent := r.Header.Values("DPoP")
	if len(sent) != 1 {
		return "", errors.New("exactly one DPoP proof is required")
	}
	var header struct {
		Type string `json:"typ"`
		Alg  string `json:"alg"`
		JWK  struct {
			Type  string `json:"kty"`
			Curve string `json:"crv"`
			X     string `json:"x"`
			D     string `json:"d"`
		} `json:"jwk"`
	}
	var claims struct {
		ID     string `json:"jti"`
		Method string `json:"htm"`
		URL    string `json:"htu"`
		Issued int64  `json:"iat"`
		Token  string `json:"ath"`
		Nonce  string `json:"nonce"`
	}
	err := readJWT(sent[0], &header, &claims, func() (ed25519.PublicKey, error) {
		public, err := base64.RawURLEncoding.DecodeString(header.JWK.X)
		if err != nil || len(public) != ed25519.PublicKeySize || header.Type != "dpop+jwt" || header.Alg != "EdDSA" ||
			header.JWK.Type != "OKP" || header.JWK.Curve != "Ed25519" || header.JWK.D != "" {
			return nil, errors.New("the proof's header is wrong")
		}
		return public, nil
	})
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(token))
	age := p.now().Sub(time.Unix(claims.Issued, 0))
	switch {
	case claims.Method != r.Method || claims.URL != p.URL+r.URL.Path:
		return "", errors.New("the proof is for another request")
	case age > time.Minute || age < -skew:
		return "", errors.New("the proof is too old, or from the future")
	case token != "" && claims.Token != b64(hash[:]):
		return "", errors.New("the proof is for another access token")
	case claims.ID == "" || p.strict.used["proof "+claims.ID]:
		return "", errors.New("jti is missing or was used")
	}
	p.strict.used["proof "+claims.ID] = true
	if p.faults.DemandNonce && claims.Nonce != p.strict.nonce {
		return "", errNonce
	}
	thumbprint := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + header.JWK.X + `"}`))
	return b64(thumbprint[:]), nil
}

// proofError answers a request whose proof was refused.
func (p *Provider) proofError(w http.ResponseWriter, status int, err error) {
	code := "invalid_dpop_proof"
	if errors.Is(err, errNonce) {
		code = errNonce.Error()
		w.Header().Set("DPoP-Nonce", p.strict.nonce)
	}
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `DPoP error="`+code+`"`)
	}
	writeJSON(w, status, map[string]string{"error": code, "error_description": err.Error()})
}

func randomHex() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // never fails
	return hex.EncodeToString(raw)
}

// push stores a sign-in request of the authenticated client.
func (p *Provider) push(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.strict == nil {
		http.NotFound(w, r)
		return
	}
	p.pushHits++
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.PostFormValue("request_uri") != "" {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if err := p.checkClient(r); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client", "error_description": err.Error()})
		return
	}
	uri := requestURIPrefix + randomHex()
	p.strict.pushed[uri] = r.PostForm
	writeJSON(w, http.StatusCreated, map[string]any{"request_uri": uri, "expires_in": 60})
}

// PushHits is how many requests reached the pushed request endpoint.
func (p *Provider) PushHits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pushHits
}

// pushedRequest returns the parameters behind an authorization request,
// which may hold client_id and request_uri and nothing else. Each works
// once.
func (p *Provider) pushedRequest(q url.Values) (url.Values, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.strict == nil {
		return q, nil
	}
	uri := q.Get("request_uri")
	request, ok := p.strict.pushed[uri]
	if !ok || len(q) != 2 || q.Get("client_id") != p.ClientID {
		return nil, errors.New("the request was not pushed, or says more than which one it is")
	}
	delete(p.strict.pushed, uri)
	return request, nil
}

// checkTokenRequest authenticates the client and its proof at the token
// endpoint, answers when either is wrong, and binds the access token.
func (p *Provider) checkTokenRequest(w http.ResponseWriter, r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.checkClient(r); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client", "error_description": err.Error()})
		return false
	}
	key, err := p.checkProof(r, "")
	if err != nil {
		p.proofError(w, http.StatusBadRequest, err)
		return false
	}
	p.strict.bound = key
	return true
}

// checkTokenUse requires the access token as DPoP with a proof of its key.
func (p *Provider) checkTokenUse(w http.ResponseWriter, r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Header.Get("Authorization") != "DPoP "+accessToken {
		p.proofError(w, http.StatusUnauthorized, errors.New("not the access token, or not as DPoP"))
		return false
	}
	key, err := p.checkProof(r, accessToken)
	if err == nil && key != p.strict.bound {
		err = errors.New("the access token belongs to another key")
	}
	if err != nil {
		p.proofError(w, http.StatusUnauthorized, err)
		return false
	}
	return true
}
