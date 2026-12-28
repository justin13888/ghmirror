//go:build unix

package cli

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

var publicAddr = regexp.MustCompile(`"msg":"http server listening"[^\n]*"addr":"([^"]+)"`)

// publicURL waits for the public server and returns its base URL.
func (s *serving) publicURL() string {
	s.t.Helper()
	s.stderr.waitFor(s.t, `"msg":"http server listening"`)
	m := publicAddr.FindStringSubmatch(s.stderr.String())
	if m == nil {
		s.t.Fatalf("no address in the listening record:\n%s", s.stderr.String())
	}
	return "http://" + m[1]
}

// anonymous requests a path of the public port without following
// redirects, and returns the status and the Location.
func anonymous(t *testing.T, method, url string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header.Get("Location")
}

// checkPublic asserts the public port is the real handler: closed without
// authentication, the stylesheet and sign-in open, pushes refused.
func checkPublic(t *testing.T, base string) {
	t.Helper()
	for target, want := range map[string]int{
		"/":                 http.StatusFound,
		"/-/status":         http.StatusFound,
		"/acme/app":         http.StatusFound,
		"/static/style.css": http.StatusOK,
		"/acme/app.git/info/refs?service=git-upload-pack": http.StatusUnauthorized,
		"/acme/app.git/HEAD":                              http.StatusForbidden,
	} {
		code, location := anonymous(t, http.MethodGet, base+target)
		if code != want || (code == http.StatusFound && !strings.HasPrefix(location, "/auth/login")) {
			t.Errorf("GET %s = %d (Location %q), want %d", target, code, location, want)
		}
	}
}

// `serve` with the real wiring serves the public port in the writer, after
// the scheduler in start order (so it is the first to stop), and reports
// it ready.
func TestServeRunsThePublicServer(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	s := startServe(t, githubEnviron(gh, t.TempDir()), wireServe, nil)
	c := s.components()
	services := c.Services()
	if i, j := slices.Index(services, SchedulerService), slices.Index(services, PublicService); i < 0 || j != len(services)-1 || i > j {
		t.Fatalf("services = %v", services)
	}
	base := s.publicURL()
	s.stderr.waitFor(t, `"msg":"all services started"`)
	checkPublic(t, base)
	if code, body := get(t, "http://"+c.Ops.Addr()+"/readyz"); code != 200 || !strings.Contains(body, `{"name":"`+PublicListenerReadyCheck+`","ok":true}`) {
		t.Errorf("readyz = %d %s", code, body)
	}
	// Each request is logged by route, by the same logger as everything else.
	s.stderr.waitFor(t, `"route":"/static/style.css"`)

	s.cancel()
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit %d\n%s", code, s.stderr.String())
	}
	if !strings.Contains(s.stderr.String(), `"msg":"http server stopped"`) {
		t.Errorf("the public server did not report stopping:\n%s", s.stderr.String())
	}
	if conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://")); err == nil {
		_ = conn.Close()
		t.Error("the public port still accepts connections after shutdown")
	}
}

// A process that is not the writer serves too: no scheduler, the same
// public port.
func TestServeReadOnlyRunsThePublicServer(t *testing.T) {
	dir, _, _ := heldDataDir(t, true)
	s := startServe(t, serveEnviron(dir), wireServe, func(a *App) { a.lockWait = 0 })
	c := s.components()
	if services := c.Services(); slices.Contains(services, SchedulerService) || !slices.Contains(services, PublicService) {
		t.Fatalf("services = %v", services)
	}
	base := s.publicURL()
	s.stderr.waitFor(t, `"msg":"all services started"`)
	checkPublic(t, base)
	s.cancel()
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit %d\n%s", code, s.stderr.String())
	}
}

// What stops the public server from being built stops the startup, with
// the reason: a port in use, an unreadable client secret.
func TestServePublicServerFailures(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	first := startServe(t, githubEnviron(gh, t.TempDir()), wireServe, nil)
	first.components()
	taken := strings.TrimPrefix(first.publicURL(), "http://")
	for name, tc := range map[string]struct{ env, want string }{
		"port in use":    {"GHM_HTTP_ADDR=" + taken, "http server: listen on " + taken},
		"missing secret": {"GHM_OIDC_CLIENT_SECRET_FILE=/nonexistent/secret", "read secret file"},
		"no secret":      {"GHM_OIDC_CLIENT_SECRET_FILE=", "exactly one of GHM_OIDC_CLIENT_SECRET_FILE and GHM_OIDC_CLIENT_KEY_FILE"},
	} {
		s := startServe(t, githubEnviron(gh, t.TempDir(), tc.env), wireServe, nil)
		if code := s.wait(); code != ExitFailure || !strings.Contains(s.stderr.String(), tc.want) {
			t.Errorf("%s: exit %d\n%s", name, code, s.stderr.String())
		}
	}
}

// The OIDC check runs discovery and says what it found, or why it failed.
func TestCheckOIDC(t *testing.T) {
	idp := fakeoidc.New(t)
	gh := fakegithub.New(t, clock.System{})
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s3cret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	environ := githubEnviron(gh, t.TempDir(), "GHM_OIDC_ISSUER="+idp.URL, "GHM_OIDC_CLIENT_SECRET_FILE="+secret)

	code, out, _ := runMain(t, environ, "check")
	status, detail := reportLine(t, out, CheckOIDC)
	if code != ExitOK || status != "ok" || !strings.Contains(detail, "issuer "+idp.URL+" answers discovery") || !strings.Contains(detail, "client secret") || strings.Contains(out, "s3cret-value") {
		t.Fatalf("exit %d: %s %q", code, status, detail)
	}
	for _, line := range []string{
		"authorization endpoint " + idp.URL + "/", "token endpoint " + idp.URL + "/",
		"redirect URI to register https://mirror.example.com/auth/callback",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("the report lacks %q:\n%s", line, out)
		}
	}

	code, out, _ = runMain(t, append(environ, "GHM_OIDC_CLIENT_SECRET_FILE=/nonexistent/secret"), "check")
	if status, detail := reportLine(t, out, CheckOIDC); code != ExitFailure || status != "FAIL" || !strings.Contains(detail, "read secret file") {
		t.Errorf("missing secret: exit %d, %s %q", code, status, detail)
	}

	idp.SetFaults(fakeoidc.Faults{DiscoveryError: true})
	code, out, _ = runMain(t, environ, "check")
	if status, detail := reportLine(t, out, CheckOIDC); code != ExitFailure || status != "FAIL" || !strings.Contains(detail, "OIDC discovery at "+idp.URL) {
		t.Errorf("failing issuer: exit %d, %s %q", code, status, detail)
	}
	// An issuer that is some other web server.
	code, out, _ = runMain(t, append(environ, "GHM_OIDC_ISSUER="+gh.URL), "check")
	if status, _ := reportLine(t, out, CheckOIDC); code != ExitFailure || status != "FAIL" {
		t.Errorf("not an issuer: exit %d, %s", code, status)
	}
}

// strictEnviron is the environment of a process with a client key for the
// provider.
func strictEnviron(t *testing.T, gh *fakegithub.Server, idp *fakeoidc.Provider) []string {
	t.Helper()
	return githubEnviron(gh, t.TempDir(), "GHM_OIDC_ISSUER="+idp.URL, "GHM_OIDC_CLIENT_ID="+idp.ClientID,
		"GHM_OIDC_CLIENT_SECRET_FILE=", "GHM_OIDC_CLIENT_KEY_FILE="+idp.ClientKeyFile(t))
}

// With a client key the check prints the public half, which has to be
// registered at the provider, and fails at one that cannot work with it.
func TestCheckOIDCWithAClientKey(t *testing.T) {
	idp := fakeoidc.New(t)
	environ := strictEnviron(t, fakegithub.New(t, clock.System{}), idp)
	code, out, _ := runMain(t, environ, "check")
	status, detail := reportLine(t, out, CheckOIDC)
	if code != ExitOK || status != "ok" || !strings.Contains(detail, "client key (FAPI 2.0") {
		t.Fatalf("exit %d: %s %q", code, status, detail)
	}
	for _, line := range []string{`public key to register {"kty":"OKP","crv":"Ed25519","x":"`, "pushed request endpoint " + idp.URL + "/par"} {
		if !strings.Contains(out, line) {
			t.Errorf("the report lacks %q:\n%s", line, out)
		}
	}
	idp.SetFaults(fakeoidc.Faults{OtherAlgorithms: true})
	code, out, _ = runMain(t, environ, "check")
	if status, detail := reportLine(t, out, CheckOIDC); code != ExitFailure || status != "FAIL" || !strings.Contains(detail, "EdDSA in") {
		t.Errorf("without EdDSA: exit %d, %s\n%s", code, status, out)
	}
	code, out, _ = runMain(t, append(environ, "GHM_OIDC_CLIENT_KEY_FILE=/nonexistent/key"), "check")
	if status, detail := reportLine(t, out, CheckOIDC); code != ExitFailure || status != "FAIL" || !strings.Contains(detail, "read client key file") {
		t.Errorf("missing key: exit %d, %s %q", code, status, detail)
	}
}

// With a client key `serve` refuses a provider whose metadata lacks the
// key's algorithm, and starts while the provider does not answer.
func TestServeChecksTheProviderForAClientKey(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	idp := fakeoidc.New(t)
	idp.SetFaults(fakeoidc.Faults{OtherAlgorithms: true})
	s := startServe(t, strictEnviron(t, gh, idp), wireServe, nil)
	if code := s.wait(); code != ExitFailure || !strings.Contains(s.stderr.String(), "EdDSA in token_endpoint_auth_signing_alg_values_supported") {
		t.Errorf("without EdDSA: exit %d\n%s", code, s.stderr.String())
	}
	for name, tt := range map[string]struct {
		faults fakeoidc.Faults
		warned bool
	}{
		"up":   {fakeoidc.Faults{}, false},
		"down": {fakeoidc.Faults{DiscoveryError: true}, true},
	} {
		idp := fakeoidc.New(t)
		idp.SetFaults(tt.faults)
		s := startServe(t, strictEnviron(t, gh, idp), wireServe, nil)
		s.components()
		s.stderr.waitFor(t, `"msg":"all services started"`)
		if warned := strings.Contains(s.stderr.String(), "could not be checked at startup"); warned != tt.warned {
			t.Errorf("%s: warned = %v, want %v", name, warned, tt.warned)
		}
		s.cancel()
		if code := s.wait(); code != ExitOK {
			t.Errorf("%s: exit %d\n%s", name, code, s.stderr.String())
		}
	}
}

// With machine tokens on, `check` says where the provider is asked about
// them, and `check` and `serve` refuse one that cannot be asked.
func TestMachineTokensNeedIntrospection(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	idp := fakeoidc.New(t)
	environ := githubEnviron(gh, t.TempDir(), "GHM_OIDC_ISSUER="+idp.URL, "GHM_OIDC_CLIENT_ID="+idp.ClientID,
		"GHM_OIDC_CLIENT_SECRET_FILE="+idp.ClientSecretFile(t), "GHM_OIDC_MACHINE_AUDIENCE=ghmirror-machines")
	code, out, _ := runMain(t, environ, "check")
	for _, line := range []string{"introspection endpoint " + idp.URL + "/introspect", "machine token audience ghmirror-machines"} {
		if code != ExitOK || !strings.Contains(out, line) {
			t.Errorf("exit %d, the report lacks %q:\n%s", code, line, out)
		}
	}
	idp.SetIntrospectionFaults(fakeoidc.IntrospectionFaults{Missing: true})
	code, out, _ = runMain(t, environ, "check")
	if status, detail := reportLine(t, out, CheckOIDC); code != ExitFailure || status != "FAIL" || !strings.Contains(detail, "introspection_endpoint") {
		t.Errorf("without introspection: exit %d, %s %q", code, status, detail)
	}
	s := startServe(t, environ, wireServe, nil)
	if code := s.wait(); code != ExitFailure || !strings.Contains(s.stderr.String(), "what machine tokens need: introspection_endpoint") {
		t.Errorf("serve without introspection: exit %d\n%s", code, s.stderr.String())
	}
}
