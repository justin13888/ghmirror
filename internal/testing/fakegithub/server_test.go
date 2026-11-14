package fakegithub

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// jwt signs claims the way the App client does, with any header and key.
func jwt(t *testing.T, key *rsa.PrivateKey, alg string, iss any, iat, exp time.Time) string {
	t.Helper()
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": alg, "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"iss": iss, "iat": iat.Unix(), "exp": exp.Unix()})
	signed := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signed + "." + enc.EncodeToString(sig)
}

// request sends one API request and returns the status and decoded body.
func request(t *testing.T, method, url, bearer string) (int, map[string]any, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body) // a list decodes to nothing, which is fine here
	return resp.StatusCode, body, resp.Header
}

func TestJWTIsVerifiedLikeGitHub(t *testing.T) {
	clk := clock.NewFake(t0)
	s := New(t, clk)
	s.AddInstallation(1, "acme")
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := fmt.Sprint(AppID)
	good := jwt(t, s.Key(), "RS256", app, t0.Add(-time.Minute), t0.Add(9*time.Minute))
	if status, _, h := request(t, http.MethodGet, s.URL+Installations, good); status != 200 || h.Get("X-RateLimit-Remaining") == "" {
		t.Fatalf("valid JWT: %d", status)
	}
	parts := strings.Split(good, ".")
	for name, token := range map[string]string{
		"no token":       "",
		"an opaque one":  "ghs_notajwt",
		"foreign key":    jwt(t, other, "RS256", app, t0.Add(-time.Minute), t0.Add(9*time.Minute)),
		"wrong issuer":   jwt(t, s.Key(), "RS256", "1", t0.Add(-time.Minute), t0.Add(9*time.Minute)),
		"numeric issuer": jwt(t, s.Key(), "RS256", AppID, t0.Add(-time.Minute), t0.Add(9*time.Minute)),
		"wrong alg":      jwt(t, s.Key(), "HS256", app, t0.Add(-time.Minute), t0.Add(9*time.Minute)),
		"iat ahead":      jwt(t, s.Key(), "RS256", app, t0.Add(time.Minute), t0.Add(9*time.Minute)),
		"expired":        jwt(t, s.Key(), "RS256", app, t0.Add(-20*time.Minute), t0),
		"exp too far":    jwt(t, s.Key(), "RS256", app, t0.Add(-time.Minute), t0.Add(11*time.Minute)),
		"tampered":       parts[0] + "." + parts[1] + "x." + parts[2],
		"bad base64":     "a.b.c",
	} {
		if status, body, _ := request(t, http.MethodGet, s.URL+Installations, token); status != 401 || body["message"] == "" {
			t.Errorf("%s: status %d, %v", name, status, body)
		}
	}
	if s.BadJWTs() != 11 {
		t.Errorf("BadJWTs = %d, want 11", s.BadJWTs())
	}
	// The same JWT is refused once the clock has passed its exp.
	clk.Advance(9 * time.Minute)
	if status, _, _ := request(t, http.MethodPost, s.URL+"/app/installations/1/access_tokens", good); status != 401 {
		t.Errorf("JWT at its exp: %d", status)
	}
	if status, _, _ := request(t, http.MethodGet, s.URL+"/user", good); status != 404 {
		t.Errorf("unknown endpoint: %d", status)
	}
	calls := s.Calls()
	if len(calls) != 14 || calls[0] != (Call{Endpoint: Installations, Page: 1, Status: 200}) || calls[13].Endpoint != "unknown" {
		t.Errorf("Calls = %+v", calls)
	}
	s.ResetCalls()
	if s.Count("") != 0 {
		t.Error("ResetCalls kept calls")
	}
}

// A token the fake issued is the only credential the protected upstream
// accepts, only while it is valid, and only for its installation's
// repositories.
func TestTokensGuardTheUpstream(t *testing.T) {
	clk := clock.NewFake(t0)
	s := New(t, clk)
	up := fakeupstream.New(t)
	s.ProtectUpstream(up)
	s.AddInstallation(1, "acme")
	s.AddInstallation(2, "other")
	up.Create("acme/app").Commit("main", "one")
	up.Create("other/tool").Commit("main", "one")
	s.AddRepo(1, Repo{ID: 10, FullName: "Acme/App"})
	s.AddRepo(2, Repo{ID: 20, FullName: "other/tool"})

	mint := func(installation int64) string {
		t.Helper()
		bearer := jwt(t, s.Key(), "RS256", fmt.Sprint(AppID), clk.Now().Add(-time.Minute), clk.Now().Add(9*time.Minute))
		status, body, _ := request(t, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", s.URL, installation), bearer)
		tok, _ := body["token"].(string)
		if status != 201 || tok == "" || body["expires_at"] != clk.Now().Add(time.Hour).Format(time.RFC3339) {
			t.Fatalf("token for installation %d: %d %v", installation, status, body)
		}
		return tok
	}
	fetch := func(user, pass, repo string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
			up.URL+"/"+repo+".git/info/refs?service=git-upload-pack", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(user, pass)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	tok1, tok2 := mint(1), mint(2)
	for name, tc := range map[string]struct {
		user, pass, repo string
		want             int
	}{
		"its own repository":        {"x-access-token", tok1, "acme/app", 200},
		"the other installation's":  {"x-access-token", tok1, "other/tool", 401},
		"second installation":       {"x-access-token", tok2, "other/tool", 200},
		"wrong username":            {"git", tok1, "acme/app", 401},
		"the upstream's old secret": {fakeupstream.DefaultUsername, fakeupstream.DefaultPassword, "acme/app", 401},
		"a made-up token":           {"x-access-token", "ghs_fake1xdeadbeef", "acme/app", 401},
		"a repository not granted":  {"x-access-token", tok1, "acme/secret", 401},
	} {
		if got := fetch(tc.user, tc.pass, tc.repo); got != tc.want {
			t.Errorf("%s: HTTP %d, want %d", name, got, tc.want)
		}
	}
	list := func(tok string) (int, any) {
		status, body, _ := request(t, http.MethodGet, s.URL+Repositories+"?per_page=100", tok)
		return status, body["total_count"]
	}
	if status, total := list(tok1); status != 200 || total != float64(1) {
		t.Fatalf("listing with a valid token: %d, %v", status, total)
	}

	// Expiry by the clock, one second before and at expires_at.
	clk.Advance(time.Hour - time.Second)
	if fetch("x-access-token", tok1, "acme/app") != 200 {
		t.Fatal("token refused before it expired")
	}
	clk.Advance(time.Second)
	if status, _ := list(tok1); fetch("x-access-token", tok1, "acme/app") != 401 || status != 401 {
		t.Fatal("expired token accepted")
	}
	// Revocation, suspension, transfer and removal.
	tok1, tok2 = mint(1), mint(2)
	s.RevokeTokens()
	if status, _ := list(tok2); fetch("x-access-token", tok1, "acme/app") != 401 || status != 401 {
		t.Fatal("revoked token accepted")
	}
	tok1 = mint(1)
	s.Suspend(1)
	if fetch("x-access-token", tok1, "acme/app") != 401 {
		t.Fatal("token of a suspended installation accepted")
	}
	s.Unsuspend(1)
	s.TransferRepo(10, 2, "other/app")
	tok2 = mint(2)
	if fetch("x-access-token", tok1, "acme/app") != 401 {
		t.Fatal("token accepted for a repository that was transferred away")
	}
	s.RemoveRepo(20)
	if fetch("x-access-token", tok2, "other/tool") != 401 {
		t.Fatal("token accepted for a repository that was removed")
	}
	s.RemoveInstallation(2)
	if status, _ := list(tok2); status != 401 || len(s.Tokens()) != 6 {
		t.Fatalf("after uninstalling: %d, %d tokens issued", status, len(s.Tokens()))
	}
}
