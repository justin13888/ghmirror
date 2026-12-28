//go:build e2e_dex && unix

// Package dex checks OIDC interoperability with a real provider: the real
// ghmirror binary signs a user in against Dex running in a container.
// `mise run e2e:dex` runs it; it needs podman or docker.
package dex

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/test/e2e/relay"
	"github.com/justin13888/ghmirror/test/e2e/signin"
	"github.com/justin13888/ghmirror/test/e2e/signin/interop"
)

const (
	clientID     = "ghmirror"
	clientSecret = "dex-interop-client-secret" //nolint:gosec // G101: a fixture for a throwaway Dex
	email        = "ada@example.com"
	password     = "password"
	// passwordHash is bcrypt("password"), the hash Dex's own examples use.
	passwordHash = "$2a$10$2b2cU8CPhOTaGrs1HRQuAueS7JTT5ZHsHSzYiFPm1leZck7Mc8T4W" //nolint:gosec // G101: see above

	deadline = 2 * time.Minute
)

func TestDexSignIn(t *testing.T) {
	engine := interop.Engine(t)
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	// Both URLs are named before what answers there exists: the issuer is
	// written into Dex's configuration, the public URL is its redirect
	// target. Each is a relay this test holds; Dex gets its host port from
	// the container engine and ghmirror its ports from the kernel.
	idpDoor, door := relay.New(t), relay.New(t)
	issuer := "http://" + idpDoor.Addr() + "/dex"
	public := "http://" + door.Addr()
	idpDoor.To(startDex(ctx, t, engine, issuer, public))
	interop.WaitOK(ctx, t, issuer+"/.well-known/openid-configuration")

	secretFile := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(secretFile, []byte(clientSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	door.To(interop.Serve(ctx, t, public,
		"GHM_OIDC_ISSUER="+issuer, "GHM_OIDC_CLIENT_ID="+clientID, "GHM_OIDC_CLIENT_SECRET_FILE="+secretFile).Public)

	if err := signin.Anonymous(ctx, public); err != nil {
		t.Fatal(err)
	}
	client, err := signin.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	flow := signin.Flow{Client: client, PublicURL: public, Email: email, Password: password}
	if err := flow.SignIn(ctx); err != nil {
		t.Fatalf("sign in through Dex: %v", err)
	}
	cred, err := flow.Credential(ctx)
	if err != nil {
		t.Fatalf("mint a clone credential: %v", err)
	}

	// A wrong password must not sign anyone in.
	other, err := signin.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := (signin.Flow{Client: other, PublicURL: public, Email: email, Password: "wrong"}).SignIn(ctx); err == nil {
		t.Fatal("a wrong password signed in")
	}

	// The credential works as an HTTP Basic password for git; without it
	// the git endpoints answer 401.
	for user, want := range map[string]int{"": http.StatusUnauthorized, "git": http.StatusNotFound} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, public+"/nobody/nothing.git/info/refs?service=git-upload-pack", nil)
		if err != nil {
			t.Fatal(err)
		}
		if user != "" {
			req.SetBasicAuth(user, cred)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("git info/refs as %q: %s, want %d", user, resp.Status, want)
		}
	}
}

// startDex runs Dex with one confidential client and one password user,
// published on a host port the container engine picks, and returns that
// address.
func startDex(ctx context.Context, t *testing.T, engine, issuer, public string) string {
	t.Helper()
	config := fmt.Sprintf(`issuer: %s
storage:
  type: memory
web:
  http: 0.0.0.0:5556
oauth2:
  skipApprovalScreen: true
enablePasswordDB: true
staticClients:
  - id: %s
    name: ghmirror
    secret: %s
    redirectURIs:
      - %s/auth/callback
staticPasswords:
  - email: %s
    hash: "%s"
    username: ada
    userID: 08a8684b-db88-4b73-90a9-3cd1661f5466
`, issuer, clientID, clientSecret, public, email, passwordHash)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // G302: read by the container's user
		t.Fatal(err)
	}
	file := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(file, []byte(config), 0o644); err != nil { //nolint:gosec // G306: fixtures only
		t.Fatal(err)
	}
	name := interop.Start(ctx, t, engine,
		"--publish", "127.0.0.1::5556", // any free host port
		"--volume", file+":/etc/dex/config.yaml:ro,Z",
		interop.Image(t), "dex", "serve", "/etc/dex/config.yaml")
	return interop.HostAddr(ctx, t, engine, name, "5556")
}
