package github

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

func TestLoadKey(t *testing.T) {
	e := newEnv(t)
	for _, pkcs8 := range []bool{false, true} {
		key, err := LoadKey(e.gh.KeyFile(pkcs8))
		if err != nil || !key.Equal(e.gh.Key()) {
			t.Errorf("LoadKey(pkcs8=%v): %v", pkcs8, err)
		}
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, content := range map[string][]byte{
		"empty.pem":   nil,
		"text.pem":    []byte("not a key"),
		"ec.pem":      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}),
		"cert.pem":    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}),
		"broken1.pem": pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("SECRETBYTES")}),
		"broken8.pem": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("SECRETBYTES")}),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKey(path)
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "U0VDUkVU") {
			t.Errorf("LoadKey(%s) = %v", name, err)
		}
	}
	if _, err := LoadKey(filepath.Join(dir, "missing.pem")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing key file: %v", err)
	}
}

func TestJWTClaims(t *testing.T) {
	e := newEnv(t)
	tok, err := signJWT(e.gh.Key(), fakegithub.AppID, t0)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts", len(parts))
	}
	var header, claims map[string]any
	for i, v := range []*map[string]any{&header, &claims} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
	}
	if header["alg"] != "RS256" || header["typ"] != "JWT" {
		t.Errorf("header = %v", header)
	}
	if claims["iat"] != float64(t0.Unix()-60) || claims["exp"] != float64(t0.Unix()+540) ||
		claims["iss"] != strconv.Itoa(fakegithub.AppID) || len(claims) != 3 {
		t.Errorf("claims = %v", claims)
	}
	// The fake verifies signature and claims like GitHub; a JWT signed by
	// another App's key is refused.
	if _, err := e.c.Installations(context.Background()); err != nil || e.gh.BadJWTs() != 0 {
		t.Fatalf("valid JWT refused: %v", err)
	}
	other, err := New(Options{AppID: fakegithub.AppID + 1, Key: e.gh.Key(), APIURL: e.gh.URL, GitURL: e.gh.URL, Clock: e.clock})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Installations(context.Background()); !isStatus(err, http.StatusUnauthorized) || e.gh.BadJWTs() != 1 {
		t.Fatalf("foreign JWT: %v", err)
	}
}

func TestTokenCache(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 3)
	e.fill(2, 10, 1)
	ctx := context.Background()
	minted := func() int { return e.gh.Count(fakegithub.AccessTokens) }

	// Single flight: many concurrent callers, one token request.
	var wg sync.WaitGroup
	got := make([]string, 16)
	for i := range got {
		wg.Go(func() {
			tok, err := e.c.Token(ctx, 1)
			if err != nil {
				t.Error(err)
			}
			got[i] = tok
		})
	}
	wg.Wait()
	for _, tok := range got {
		if tok != got[0] || tok == "" {
			t.Fatalf("callers got different tokens")
		}
	}
	if minted() != 1 {
		t.Fatalf("token requests = %d, want 1", minted())
	}
	first := got[0]

	// Another installation has its own token.
	if tok, err := e.c.Token(ctx, 2); err != nil || tok == first || minted() != 2 {
		t.Fatalf("installation 2: %v", err)
	}

	// Reused until ten minutes before expiry (lifetime is one hour).
	e.clock.Advance(50*time.Minute - time.Second)
	if tok, _ := e.c.Token(ctx, 1); tok != first || minted() != 2 {
		t.Fatal("token replaced before the refresh window")
	}
	e.clock.Advance(time.Second)
	second, err := e.c.Token(ctx, 1)
	if err != nil || second == first || minted() != 3 {
		t.Fatalf("token not refreshed 10 minutes before expiry: %v", err)
	}

	// A forced refresh replaces the rejected token once; a caller holding
	// the same stale token afterwards gets the replacement for free.
	third, err := e.c.RefreshToken(ctx, 1, second)
	if err != nil || third == second || minted() != 4 {
		t.Fatalf("forced refresh: %v", err)
	}
	if again, _ := e.c.RefreshToken(ctx, 1, second); again != third || minted() != 4 {
		t.Fatal("a second caller with the same stale token minted again")
	}

	creds, err := e.c.Credentials(ctx, 1)
	if err != nil || creds.Username != "x-access-token" || creds.Password != third || creds.Origin != "https://git.example" {
		t.Fatalf("Credentials = %+v, %v", creds, err)
	}
	fresh, err := e.c.RefreshCredentials(ctx, 1, creds)
	if err != nil || fresh.Password == third || minted() != 5 {
		t.Fatalf("RefreshCredentials: %v", err)
	}
	if same, _ := e.c.RefreshCredentials(ctx, 1, nil); same.Password != fresh.Password {
		t.Fatal("RefreshCredentials without stale credentials minted")
	}

	if _, err := e.c.Token(ctx, 0); err == nil {
		t.Error("installation 0 accepted")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	e.c.entry(1).sem <- struct{}{}
	if _, err := e.c.Token(canceled, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("waiting for the token with a cancelled context: %v", err)
	}
	<-e.c.entry(1).sem
}

// A token revoked while the cache still believes in it: the API answers 401,
// the client refreshes once and the listing is complete.
func TestRevokedTokenIsReplacedOnce(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 150)
	ctx := context.Background()
	if _, err := e.c.Repositories(ctx, 1); err != nil {
		t.Fatal(err)
	}
	e.gh.RevokeTokens()
	e.gh.ResetCalls()
	repos, err := e.c.Repositories(ctx, 1)
	if err != nil || len(repos) != 150 {
		t.Fatalf("after revocation: %d, %v", len(repos), err)
	}
	if e.gh.Count(fakegithub.AccessTokens) != 1 || e.gh.Count(fakegithub.Repositories) != 3 {
		t.Errorf("calls after revocation = %+v", e.gh.Calls())
	}
	// When the replacement is refused too, that is an error, not a loop.
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Repositories, Status: 401, Times: -1})
	e.gh.ResetCalls()
	if _, err := e.c.Repositories(ctx, 1); !isStatus(err, http.StatusUnauthorized) {
		t.Fatalf("persistent 401: %v", err)
	}
	if e.gh.Count(fakegithub.AccessTokens) != 1 || e.gh.Count(fakegithub.Repositories) != 2 {
		t.Errorf("calls with a persistent 401 = %+v", e.gh.Calls())
	}
}

// A failed token request is remembered briefly, so a queue of repositories
// waiting for the same installation does not repeat it one by one.
func TestTokenFailureIsRememberedBriefly(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 1)
	ctx := context.Background()
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AccessTokens, Status: 500, Times: -1})
	_, first := e.c.Token(ctx, 1)
	_, second := e.c.Token(ctx, 1)
	if first == nil || second == nil || e.gh.Count(fakegithub.AccessTokens) != 1 {
		t.Fatalf("errors %v / %v after %d requests", first, second, e.gh.Count(fakegithub.AccessTokens))
	}
	e.clock.Advance(mintRetryAfter)
	if _, err := e.c.Token(ctx, 1); err == nil || e.gh.Count(fakegithub.AccessTokens) != 2 {
		t.Fatal("no new attempt after the remembered failure aged out")
	}
	e.gh.ClearFaults()
	e.clock.Advance(mintRetryAfter)
	if _, err := e.c.Token(ctx, 1); err != nil {
		t.Fatal(err)
	}
}

// Nothing the client reports about itself contains a token or the JWT.
func TestTokensStayOutOfLogsSpansAndErrors(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 150)
	ctx := context.Background()
	var errs []string
	note := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	_, err := e.c.Repositories(ctx, 1)
	note(err)
	for _, f := range []fakegithub.Fault{
		{Endpoint: fakegithub.Repositories, Status: 500}, {Endpoint: fakegithub.Repositories, Drop: true},
		{Endpoint: fakegithub.Repositories, Hang: true}, {Endpoint: fakegithub.Repositories, Garbage: true},
		{Endpoint: fakegithub.Repositories, Status: 401, Times: 2}, {Endpoint: fakegithub.Repositories, Status: 403},
	} {
		e.c.http.Timeout = 5 * time.Second
		if f.Hang {
			e.c.http.Timeout = 500 * time.Millisecond
		}
		e.gh.Inject(f)
		_, err := e.c.Repositories(ctx, 1)
		note(err)
		e.clock.Advance(2 * time.Minute)
	}
	if len(errs) != 6 {
		t.Fatalf("got %d errors, want 6: %v", len(errs), errs)
	}
	if err := e.trace.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var spans strings.Builder
	for _, s := range e.spans.GetSpans() {
		spans.WriteString(s.Name)
		for _, a := range s.Attributes {
			spans.WriteString(" " + string(a.Key) + "=" + fmt.Sprint(a.Value.AsInterface()))
		}
	}
	if !strings.Contains(spans.String(), "github GET /installation/repositories github.endpoint=/installation/repositories http.status_code=200") {
		t.Errorf("spans = %s", spans.String())
	}
	tokens := e.gh.Tokens()
	if len(tokens) < 2 {
		t.Fatalf("only %d tokens issued", len(tokens))
	}
	haystack := e.logs.String() + spans.String() + strings.Join(errs, "\n")
	for _, tok := range tokens {
		if strings.Contains(haystack, tok) {
			t.Fatalf("token %q leaked", tok)
		}
	}
	for _, marker := range []string{"ghs_", "eyJhbGciOiJSUzI1NiIs", "Bearer"} {
		if strings.Contains(haystack, marker) {
			t.Errorf("%q appears in logs, spans or errors", marker)
		}
	}
	if !strings.Contains(e.logs.String(), `"endpoint":"/installation/repositories"`) {
		t.Error("API calls are not logged")
	}
}
