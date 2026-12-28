//go:build e2e_symbolon && unix

// Package symbolon checks that the strict mode works with a real provider
// that enforces FAPI 2.0: the real ghmirror binary signs a user in against
// symbolon running in a container, with the app's `keys` set and none of its
// `legacy_` settings. `mise run e2e:symbolon` runs it; it needs podman or
// docker.
package symbolon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/auth"
	"github.com/justin13888/ghmirror/test/e2e/relay"
	"github.com/justin13888/ghmirror/test/e2e/signin"
	"github.com/justin13888/ghmirror/test/e2e/signin/interop"
)

const (
	clientID = "ghmirror"
	// rpID is the domain of the passkeys. symbolon allows plain http, for
	// itself and for the app, on localhost only.
	rpID     = "localhost"
	deadline = 2 * time.Minute
)

func TestSymbolonSignIn(t *testing.T) {
	engine, image := interop.Engine(t), interop.Image(t)
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	idpDoor, door := relay.New(t), relay.New(t)
	issuer := "http://localhost:" + port(t, idpDoor.Addr())
	portal := "http://portal.localhost:" + port(t, idpDoor.Addr())
	public := "http://localhost:" + port(t, door.Addr())

	// Every key as symbolon's own commands make it.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: read by the container's user
		t.Fatal(err)
	}
	tool := func(args ...string) string {
		t.Helper()
		return output(ctx, t, engine, append([]string{"run", "--rm", "--user", "0:0", "--volume", dir + ":/etc/symbolon:ro,z", image}, args...)...)
	}
	write(t, dir, "signing.pem", tool("keygen", "signing"))
	write(t, dir, "line.key", tool("keygen", "hybrid"))
	lineKey := strings.TrimSpace(tool("public", "--key", "/etc/symbolon/line.key"))
	keyFile := write(t, t.TempDir(), "client-key.pem", tool("keygen", "app"))
	clientKey, err := auth.ReadClientKeyFile(keyFile)
	if err != nil {
		t.Fatalf("the key `symbolon keygen app` prints: %v", err)
	}
	write(t, dir, "ada.toml", "id = \"1001\"\nusername = \"ada\"\nname = \"Ada Lovelace\"\nemail = \"ada@example.com\"\n[apps]\n"+clientID+" = []\n")
	write(t, dir, "config.toml", fmt.Sprintf(`issuer = %q
rp_id = %q
session = "12h"
database = "/data/symbolon.db"
signing_keys = ["/etc/symbolon/signing.pem"]
line_key = %q
[brand]
name = "Interop"
[portal]
url = %q
[[app]]
id = %q
name = "ghmirror"
keys = ['%s']
redirect_uris = ["%s/auth/callback"]
`, issuer, rpID, lineKey, portal, clientID, clientKey.PublicJWK(), public))
	name := interop.Start(ctx, t, engine, "--publish", "127.0.0.1::8080", "--volume", dir+":/etc/symbolon:ro,z", image)
	idpDoor.To(interop.HostAddr(ctx, t, engine, name, "8080"))
	interop.WaitOK(ctx, t, issuer+"/.well-known/openid-configuration")

	// ghmirror reads the provider's metadata before it is ready.
	mirror := interop.Serve(ctx, t, public,
		"GHM_OIDC_ISSUER="+issuer, "GHM_OIDC_CLIENT_ID="+clientID, "GHM_OIDC_CLIENT_KEY_FILE="+keyFile)
	door.To(mirror.Public)
	if report := mirror.Check(ctx, t); !strings.Contains(report, clientKey.PublicJWK()) {
		t.Errorf("`ghmirror check` does not print the public key that symbolon has:\n%s", report)
	}

	b := newBrowser(ctx, t, idpDoor.Addr(), issuer, portal)
	// Somebody with the line key adds Ada and lets her make a passkey, which
	// then has to be approved.
	line := func(args ...string) string {
		return strings.TrimSpace(tool(append([]string{"line", "--key", "/etc/symbolon/line.key", "--rp-id", rpID}, args...)...))
	}
	b.post(portal+"/api/lines/use", map[string]any{"line": line("set-account", "/etc/symbolon/ada.toml")}, nil)
	var invited struct{ Invite string }
	b.post(portal+"/api/lines/use", map[string]any{"line": line("invite", "ada")}, &invited)
	b.get(portal + "/join") // sets the browser's cookie
	var asked prompt
	b.post(portal+"/api/invites/begin", map[string]any{"invite": invited.Invite}, &asked)
	key := newPasskey(t)
	b.post(portal+"/api/invites/add", map[string]any{
		"invite": invited.Invite, "name": "Laptop", "id": asked.ID, "answer": key.create(t, portal, asked.Options),
	}, nil)
	approve := []string{"exec", name, "/symbolon", "approve", "--key", "/etc/symbolon/line.key", "--server", portal + "=http://localhost:8080"}
	var waiting []struct{ Hash string }
	if err := json.Unmarshal([]byte(output(ctx, t, engine, append(approve, "--show")...)), &waiting); err != nil || len(waiting) != 1 {
		t.Fatalf("%d changes wait for approval (%v), want the passkey", len(waiting), err)
	}
	output(ctx, t, engine, append(approve, "--approve", waiting[0].Hash)...)

	// Opening the mirror leads to symbolon with nothing but a reference to
	// the request in the address, and the passkey leads back.
	var pushed url.Values
	b.client.CheckRedirect = func(r *http.Request, _ []*http.Request) error {
		if r.URL.Path == "/authorize" {
			pushed = r.URL.Query()
		}
		return nil
	}
	login := b.get(public + "/")
	request := login.Query().Get("request")
	if login.Path != "/login" || request == "" {
		t.Fatalf("opening the mirror led to %s, not to symbolon's login", login)
	}
	if len(pushed) != 2 || pushed.Get("client_id") != clientID || pushed.Get("request_uri") == "" {
		t.Errorf("the browser carried %v, want client_id and request_uri only", pushed)
	}
	b.post(issuer+"/api/requests/"+request+"/ask", nil, &asked)
	var opened struct{ Session string }
	b.post(issuer+"/api/sign-in", map[string]any{
		"request": request, "id": asked.ID, "answer": key.get(t, issuer, asked.Options),
	}, &opened)
	var onward struct{ Next string }
	b.post(issuer+"/api/requests/"+request+"/continue", map[string]any{"session": opened.Session}, &onward)
	if at := b.get(issuer + onward.Next); at.String() != public+"/" {
		t.Fatalf("after the passkey the browser is at %s, want the mirror's front page", at)
	}
	if !strings.Contains(b.body, "Ada Lovelace") {
		t.Errorf("the front page does not name the reader:\n%s", b.body)
	}
	if _, err := (signin.Flow{Client: b.client, PublicURL: public}).Credential(ctx); err != nil {
		t.Errorf("mint a clone credential: %v", err)
	}
}

func port(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec // G306: throwaway keys
		t.Fatal(err)
	}
	return path
}

// output runs the container engine and returns its standard output.
func output(ctx context.Context, t *testing.T, engine string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, engine, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %s: %v\n%s%s", engine, strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// prompt is what symbolon's pages ask a passkey.
type prompt struct {
	ID      string          `json:"id"`
	Options json.RawMessage `json:"options"`
}

// browser does what symbolon's own pages do with their API.
type browser struct {
	ctx    context.Context
	t      *testing.T
	client *http.Client
	body   string // of the last page
}

func newBrowser(ctx context.Context, t *testing.T, idp, issuer, portal string) *browser {
	t.Helper()
	resolve := map[string]string{}
	for _, origin := range []string{issuer, portal} {
		resolve[strings.TrimPrefix(origin, "http://")] = idp
	}
	client, err := signin.NewClient(resolve)
	if err != nil {
		t.Fatal(err)
	}
	client.Jar = secureJar{client.Jar}
	return &browser{ctx: ctx, t: t, client: client}
}

// secureJar treats localhost as browsers do: as trustworthy as https, so
// that it sends Secure cookies there.
type secureJar struct{ http.CookieJar }

func asSecure(u *url.URL) *url.URL {
	secure := *u
	secure.Scheme = "https"
	return &secure
}

func (j secureJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	j.CookieJar.SetCookies(asSecure(u), cookies)
}

func (j secureJar) Cookies(u *url.URL) []*http.Cookie { return j.CookieJar.Cookies(asSecure(u)) }

func (b *browser) do(method, target string, body []byte) *url.URL {
	b.t.Helper()
	req, err := http.NewRequestWithContext(b.ctx, method, target, bytes.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		b.t.Fatal(err)
	}
	b.body = string(text)
	if resp.StatusCode/100 != 2 {
		b.t.Fatalf("%s %s: %s\n%s", method, target, resp.Status, b.body)
	}
	return resp.Request.URL
}

// get opens a page and returns where its redirects ended.
func (b *browser) get(target string) *url.URL {
	b.t.Helper()
	return b.do(http.MethodGet, target, nil)
}

// post sends JSON and reads the answer into out.
func (b *browser) post(target string, in, out any) {
	b.t.Helper()
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			b.t.Fatal(err)
		}
	}
	b.do(http.MethodPost, target, body)
	if out != nil {
		if err := json.Unmarshal([]byte(b.body), out); err != nil {
			b.t.Fatalf("%s: %v in %s", target, err, b.body)
		}
	}
}
