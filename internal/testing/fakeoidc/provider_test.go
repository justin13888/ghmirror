package fakeoidc

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const redirectURI = "https://client.example/auth/callback"

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorize asks for a code and returns the redirect's query.
func authorize(t *testing.T, p *Provider, params url.Values) (int, url.Values) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(p.URL + "/authorize?" + params.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, loc.Query()
}

func authParams(p *Provider, verifier string) url.Values {
	return url.Values{
		"response_type": {"code"}, "client_id": {p.ClientID}, "redirect_uri": {redirectURI}, "scope": {"openid profile"},
		"state": {"st"}, "nonce": {"no"}, "code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"},
	}
}

// exchange posts to the token endpoint and returns status and JSON body.
func exchange(t *testing.T, p *Provider, form url.Values, basicSecret string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, p.URL+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basicSecret != "" {
		req.SetBasicAuth(url.QueryEscape(p.ClientID), url.QueryEscape(basicSecret))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	var body map[string]any
	_ = json.Unmarshal(data, &body)
	return resp.StatusCode, body
}

func tokenForm(p *Provider, code, verifier string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI},
		"code_verifier": {verifier}, "client_id": {p.ClientID},
	}
}

func TestProviderIssuesVerifiableTokens(t *testing.T) {
	p := New(t)
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })
	p.SetUser(User{Subject: "u-9", Name: "Grace", Email: "grace@example.com"})

	status, q := authorize(t, p, authParams(p, "verifier-1"))
	if status != http.StatusFound || q.Get("state") != "st" || q.Get("code") == "" {
		t.Fatalf("authorize: %d %v", status, q)
	}
	status, body := exchange(t, p, tokenForm(p, q.Get("code"), "verifier-1"), "")
	raw, _ := body["id_token"].(string)
	if status != http.StatusOK || raw == "" {
		t.Fatalf("token: %d %v", status, body)
	}
	provider, err := oidc.NewProvider(context.Background(), p.URL)
	if err != nil {
		t.Fatal(err)
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: p.ClientID, Now: func() time.Time { return now }})
	tok, err := verifier.Verify(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := tok.Claims(&claims); err != nil {
		t.Fatal(err)
	}
	if tok.Subject != "u-9" || tok.Nonce != "no" || claims.Name != "Grace" || claims.Email != "grace@example.com" {
		t.Fatalf("token: %+v %+v", tok, claims)
	}
	// The code is spent.
	if status, _ := exchange(t, p, tokenForm(p, q.Get("code"), "verifier-1"), ""); status != http.StatusBadRequest {
		t.Fatalf("second use of a code = %d", status)
	}
	if p.TokenHits() != 2 {
		t.Fatalf("TokenHits = %d", p.TokenHits())
	}

	// Each fault breaks verification in its own way.
	for name, f := range map[string]Faults{
		"nonce": {WrongNonce: true}, "audience": {WrongAudience: true}, "issuer": {WrongIssuer: true},
		"expired": {Expired: true}, "signature": {BadSignature: true},
	} {
		p.SetFaults(f)
		_, q := authorize(t, p, authParams(p, "v"))
		_, body := exchange(t, p, tokenForm(p, q.Get("code"), "v"), "")
		raw, _ := body["id_token"].(string)
		tok, err := verifier.Verify(context.Background(), raw)
		if name == "nonce" {
			if err != nil || tok.Nonce == "no" {
				t.Errorf("%s: err=%v", name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("fault %s: the token still verifies", name)
		}
	}
}

func TestProviderEnforcesTheProtocol(t *testing.T) {
	p := New(t)
	for name, mutate := range map[string]func(url.Values){
		"response_type": func(v url.Values) { v.Set("response_type", "token") },
		"client_id":     func(v url.Values) { v.Set("client_id", "someone-else") },
		"redirect_uri":  func(v url.Values) { v.Set("redirect_uri", "/relative") },
		"no PKCE":       func(v url.Values) { v.Del("code_challenge") },
		"plain PKCE":    func(v url.Values) { v.Set("code_challenge_method", "plain") },
		"no openid":     func(v url.Values) { v.Set("scope", "profile") },
	} {
		params := authParams(p, "v")
		mutate(params)
		if status, _ := authorize(t, p, params); status != http.StatusBadRequest {
			t.Errorf("authorize with bad %s = %d", name, status)
		}
	}

	code := func() string {
		_, q := authorize(t, p, authParams(p, "right"))
		return q.Get("code")
	}
	if status, _ := exchange(t, p, tokenForm(p, code(), "wrong"), ""); status != http.StatusBadRequest {
		t.Errorf("wrong PKCE verifier = %d", status)
	}
	form := tokenForm(p, code(), "right")
	form.Set("redirect_uri", "https://elsewhere.example/cb")
	if status, _ := exchange(t, p, form, ""); status != http.StatusBadRequest {
		t.Errorf("wrong redirect_uri = %d", status)
	}
	form = tokenForm(p, code(), "right")
	form.Set("grant_type", "password")
	if status, _ := exchange(t, p, form, ""); status != http.StatusBadRequest {
		t.Errorf("wrong grant type = %d", status)
	}

	p.SetClientSecret("s3cret & more")
	if status, _ := exchange(t, p, tokenForm(p, code(), "right"), ""); status != http.StatusUnauthorized {
		t.Errorf("missing client secret = %d", status)
	}
	if status, _ := exchange(t, p, tokenForm(p, code(), "right"), "nope"); status != http.StatusUnauthorized {
		t.Errorf("wrong client secret = %d", status)
	}
	if status, _ := exchange(t, p, tokenForm(p, code(), "right"), "s3cret & more"); status != http.StatusOK {
		t.Errorf("client secret over Basic = %d", status)
	}
	form = tokenForm(p, code(), "right")
	form.Set("client_secret", "s3cret & more")
	if status, _ := exchange(t, p, form, ""); status != http.StatusOK {
		t.Errorf("client secret in the form = %d", status)
	}
	p.SetClientSecret("")

	p.SetFaults(Faults{TamperState: true})
	if _, q := authorize(t, p, authParams(p, "v")); q.Get("state") == "st" {
		t.Error("TamperState left the state alone")
	}
	p.SetFaults(Faults{DenyAuthorize: true})
	if _, q := authorize(t, p, authParams(p, "v")); q.Get("error") != "access_denied" || q.Get("code") != "" {
		t.Errorf("DenyAuthorize: %v", q)
	}
	p.SetFaults(Faults{OmitIDToken: true})
	if status, body := exchange(t, p, tokenForm(p, code(), "right"), ""); status != http.StatusOK || body["id_token"] != nil {
		t.Errorf("OmitIDToken: %d %v", status, body)
	}
	p.SetFaults(Faults{TokenError: true})
	if status, _ := exchange(t, p, tokenForm(p, code(), "right"), ""); status != http.StatusInternalServerError {
		t.Errorf("TokenError = %d", status)
	}
	p.SetFaults(Faults{DiscoveryError: true})
	if _, err := oidc.NewProvider(context.Background(), p.URL); err == nil {
		t.Error("DiscoveryError: discovery still works")
	}
}

// Introspection answers only its own client, and only about tokens it
// issued that are neither expired nor revoked.
func TestIntrospection(t *testing.T) {
	p := New(t)
	p.SetClientSecret(DefaultClientSecret)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.SetNow(func() time.Time { return now })
	ask := func(token, secret string) (int, map[string]any) {
		t.Helper()
		resp, err := http.PostForm(p.URL+"/introspect", url.Values{ //nolint:gosec // G107: the fake provider
			"token": {token}, "client_id": {p.ClientID}, "client_secret": {secret},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body
	}
	token := p.IssueMachineToken(MachineToken{Subject: "bot", Audience: []string{"a"}, Expires: now.Add(time.Minute)})
	if code, body := ask(token, DefaultClientSecret); code != http.StatusOK || body["active"] != true || body["sub"] != "bot" || body["aud"] != "a" {
		t.Errorf("a good token: %d %v", code, body)
	}
	if code, body := ask(token, "wrong"); code != http.StatusUnauthorized || body["error"] != "invalid_client" {
		t.Errorf("a wrong client secret: %d %v", code, body)
	}
	if _, body := ask("unknown", DefaultClientSecret); body["active"] != false || len(body) != 1 {
		t.Errorf("an unknown token: %v", body)
	}
	now = now.Add(time.Minute)
	if _, body := ask(token, DefaultClientSecret); body["active"] != false {
		t.Errorf("an expired token: %v", body)
	}
	token = p.IssueMachineToken(MachineToken{Subject: "bot", Audience: []string{"a", "b"}, Expires: now.Add(time.Minute)})
	p.RevokeMachineToken(token)
	if _, body := ask(token, DefaultClientSecret); body["active"] != false {
		t.Errorf("a revoked token: %v", body)
	}
	if p.IntrospectionHits() != 5 {
		t.Errorf("%d hits, want 5", p.IntrospectionHits())
	}
}
