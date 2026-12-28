package fakeoidc

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type claims = map[string]any

// strictClient is a client written for these tests alone, so that each part
// of what it sends can be made wrong.
type strictClient struct {
	t    *testing.T
	p    *Provider
	key  ed25519.PrivateKey
	dpop ed25519.PrivateKey
}

func newStrictClient(t *testing.T) *strictClient {
	t.Helper()
	c := &strictClient{t: t, p: New(t), key: newKey(t), dpop: newKey(t)}
	c.p.RequireClientKey(c.key.Public().(ed25519.PublicKey))
	return c
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func sign(t *testing.T, key ed25519.PrivateKey, header, body claims) string {
	t.Helper()
	h, err1 := json.Marshal(header)
	b, err2 := json.Marshal(body)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	signed := b64(h) + "." + b64(b)
	return signed + "." + b64(ed25519.Sign(key, []byte(signed)))
}

func with(base, changes claims) claims {
	for name, value := range changes {
		base[name] = value
	}
	return base
}

// prove adds a client assertion to a form.
func (c *strictClient) prove(form url.Values, changes claims) url.Values {
	c.t.Helper()
	form.Set("client_id", c.p.ClientID)
	form.Set("client_assertion_type", assertionType)
	form.Set("client_assertion", sign(c.t, c.key, claims{"alg": "EdDSA"}, with(claims{
		"iss": c.p.ClientID, "sub": c.p.ClientID, "aud": c.p.URL, "jti": rand.Text(),
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
	}, changes)))
	return form
}

// proof is a DPoP proof with some of its claims changed.
func (c *strictClient) proof(method, path string, changes claims) string {
	c.t.Helper()
	jwk := claims{"kty": "OKP", "crv": "Ed25519", "x": b64(c.dpop.Public().(ed25519.PublicKey))}
	return sign(c.t, c.dpop, claims{"alg": "EdDSA", "typ": "dpop+jwt", "jwk": jwk},
		with(claims{"jti": rand.Text(), "htm": method, "htu": c.p.URL + path, "iat": time.Now().Unix()}, changes))
}

// send makes a request and returns the status and the JSON answer.
func (c *strictClient) send(method, path string, form url.Values, header map[string]string) (int, claims) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.p.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for name, value := range header {
		if value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	var body claims
	_ = json.Unmarshal(data, &body)
	return resp.StatusCode, body
}

// code pushes a good request and has it approved.
func (c *strictClient) code() string {
	c.t.Helper()
	status, body := c.send(http.MethodPost, "/par", c.prove(authParams(c.p, "v"), nil), nil)
	uri, _ := body["request_uri"].(string)
	if status != http.StatusCreated || uri == "" {
		c.t.Fatalf("push: %d %v", status, body)
	}
	status, q := authorize(c.t, c.p, url.Values{"client_id": {c.p.ClientID}, "request_uri": {uri}})
	if status != http.StatusFound || q.Get("code") == "" || q.Get("iss") != c.p.URL {
		c.t.Fatalf("authorize: %d %v", status, q)
	}
	if status, _ := authorize(c.t, c.p, url.Values{"client_id": {c.p.ClientID}, "request_uri": {uri}}); status != http.StatusBadRequest {
		c.t.Fatalf("a request_uri worked twice: %d", status)
	}
	return q.Get("code")
}

// The strict provider refuses everything the acceptance criterion lists, so
// that a sign-in there proves the client does none of it.
func TestAcceptance_StrictProvider(t *testing.T) {
	c := newStrictClient(t)
	if status, _ := authorize(t, c.p, authParams(c.p, "v")); status != http.StatusBadRequest {
		t.Errorf("a request that was not pushed: %d", status)
	}

	secret := authParams(c.p, "v")
	secret.Set("client_secret", DefaultClientSecret)
	used := c.prove(authParams(c.p, "v"), nil)
	if status, body := c.send(http.MethodPost, "/par", used, nil); status != http.StatusCreated {
		t.Fatalf("push: %d %v", status, body)
	}
	otherKey := *c
	otherKey.key = newKey(t)
	for name, form := range map[string]url.Values{
		"a client secret":    secret,
		"no proof":           authParams(c.p, "v"),
		"a reused jti":       used,
		"another key":        otherKey.prove(authParams(c.p, "v"), nil),
		"aud: the endpoint":  c.prove(authParams(c.p, "v"), claims{"aud": c.p.URL + "/par"}),
		"aud: a list":        c.prove(authParams(c.p, "v"), claims{"aud": []string{c.p.URL}}),
		"no jti":             c.prove(authParams(c.p, "v"), claims{"jti": ""}),
		"expired":            c.prove(authParams(c.p, "v"), claims{"exp": time.Now().Add(-time.Second).Unix()}),
		"good for ten hours": c.prove(authParams(c.p, "v"), claims{"exp": time.Now().Add(10 * time.Hour).Unix()}),
		"another sub":        c.prove(authParams(c.p, "v"), claims{"sub": "someone"}),
	} {
		if status, body := c.send(http.MethodPost, "/par", form, nil); status != http.StatusUnauthorized || body["error"] != "invalid_client" {
			t.Errorf("pushing with %s: %d %v", name, status, body)
		}
	}

	reused := c.proof(http.MethodPost, "/token", nil)
	redeem := func(proof string) (int, claims) {
		return c.send(http.MethodPost, "/token", c.prove(tokenForm(c.p, c.code(), "v"), nil), map[string]string{"DPoP": proof})
	}
	if status, body := redeem(reused); status != http.StatusOK || body["token_type"] != "DPoP" {
		t.Fatalf("token: %d %v", status, body)
	}
	for name, proof := range map[string]string{
		"no proof":        "",
		"another method":  c.proof(http.MethodGet, "/token", nil),
		"another address": c.proof(http.MethodPost, "/par", nil),
		"an old proof":    c.proof(http.MethodPost, "/token", claims{"iat": time.Now().Add(-time.Hour).Unix()}),
		"a reused proof":  reused,
		"a cut signature": reused[:len(reused)-8],
	} {
		if status, body := redeem(proof); status != http.StatusBadRequest || body["error"] != "invalid_dpop_proof" {
			t.Errorf("the token request with %s: %d %v", name, status, body)
		}
	}
	form := tokenForm(c.p, c.code(), "v")
	form.Set("client_secret", DefaultClientSecret)
	if status, body := c.send(http.MethodPost, "/token", form, map[string]string{"DPoP": c.proof(http.MethodPost, "/token", nil)}); status != http.StatusUnauthorized {
		t.Errorf("the token request with a client secret: %d %v", status, body)
	}

	hash := sha256.Sum256([]byte(accessToken))
	ath := claims{"ath": b64(hash[:])}
	stolen := *c
	stolen.dpop = newKey(t)
	// The last good token request bound the token to c.dpop.
	if status, _ := redeem(c.proof(http.MethodPost, "/token", nil)); status != http.StatusOK {
		t.Fatal("no token")
	}
	for name, tt := range map[string]struct {
		scheme, proof string
		want          int
	}{
		"its key":       {"DPoP ", c.proof(http.MethodGet, "/userinfo", ath), http.StatusOK},
		"as Bearer":     {"Bearer ", c.proof(http.MethodGet, "/userinfo", ath), http.StatusUnauthorized},
		"no proof":      {"DPoP ", "", http.StatusUnauthorized},
		"no ath":        {"DPoP ", c.proof(http.MethodGet, "/userinfo", nil), http.StatusUnauthorized},
		"another's key": {"DPoP ", stolen.proof(http.MethodGet, "/userinfo", ath), http.StatusUnauthorized},
	} {
		status, body := c.send(http.MethodGet, "/userinfo", nil, map[string]string{"Authorization": tt.scheme + accessToken, "DPoP": tt.proof})
		if status != tt.want {
			t.Errorf("userinfo with %s: %d %v, want %d", name, status, body, tt.want)
		}
	}
}
