//go:build e2e_dex && unix

// Package dex checks OIDC interoperability with a real provider: the real
// ghmirror binary signs a user in against Dex running in a container.
// `mise run e2e:dex` runs it; it needs podman or docker.
package dex

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/test/e2e/signin"
)

const (
	// dexImage is pinned by tag and digest; Dependabot does not see it, so
	// bump it by hand together with test/e2e/k8s/dex.yaml.
	dexImage = "ghcr.io/dexidp/dex:v2.46.1@sha256:65b72ca0f4b0bf6d4ada84ec21da8851782563404ac7b8f926923d27ceced9ab"

	clientID     = "ghmirror"
	clientSecret = "dex-interop-client-secret" //nolint:gosec // G101: a fixture for a throwaway Dex
	email        = "ada@example.com"
	password     = "password"
	// passwordHash is bcrypt("password"), the hash Dex's own examples use.
	passwordHash = "$2a$10$2b2cU8CPhOTaGrs1HRQuAueS7JTT5ZHsHSzYiFPm1leZck7Mc8T4W" //nolint:gosec // G101: see above

	deadline = 2 * time.Minute
)

// serverDir is where the public HTTP server lives once it is merged.
const serverDir = "../../../internal/server"

func TestDexSignIn(t *testing.T) {
	if _, err := os.Stat(serverDir); err != nil {
		banner := strings.Repeat("=", 78)
		fmt.Printf("\n%s\nSKIPPED: the Dex OIDC interoperability test did NOT run.\n"+
			"internal/server (the public HTTP server, pull request #11) is not in this\n"+
			"tree, so `ghmirror serve` has no sign-in to test. The test runs by itself as\n"+
			"soon as that directory exists.\n%s\n\n", banner, banner)
		t.Skip("internal/server is absent: nothing serves the sign-in yet")
	}
	engine := containerEngine(t)
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	dexPort, publicPort, opsPort := freePort(t), freePort(t), freePort(t)
	issuer := fmt.Sprintf("http://127.0.0.1:%d/dex", dexPort)
	public := fmt.Sprintf("http://127.0.0.1:%d", publicPort)
	startDex(ctx, t, engine, dexPort, issuer, public)

	gh := fakegithub.New(t, clock.System{})
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "client-secret")
	if err := os.WriteFile(secretFile, []byte(clientSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "ghmirror")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../../../cmd/ghmirror").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	var logs bytes.Buffer
	serve := exec.Command(bin, "serve")
	serve.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GHM_DATA_DIR=" + filepath.Join(dir, "data"),
		"GHM_APP_ID=" + strconv.Itoa(fakegithub.AppID),
		"GHM_APP_KEY_FILE=" + gh.KeyFile(false),
		"GHM_GITHUB_API_URL=" + gh.URL,
		"GHM_PUBLIC_URL=" + public,
		"GHM_HTTP_ADDR=127.0.0.1:" + strconv.Itoa(publicPort),
		"GHM_OPS_ADDR=127.0.0.1:" + strconv.Itoa(opsPort),
		"GHM_OIDC_ISSUER=" + issuer,
		"GHM_OIDC_CLIENT_ID=" + clientID,
		"GHM_OIDC_CLIENT_SECRET_FILE=" + secretFile,
	}
	serve.Stderr = &logs
	if err := os.Mkdir(filepath.Join(dir, "data"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = serve.Process.Kill()
		_ = serve.Wait()
		if t.Failed() {
			t.Logf("ghmirror logs:\n%s", logs.String())
		}
	})
	waitOK(ctx, t, fmt.Sprintf("http://127.0.0.1:%d/readyz", opsPort))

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

func containerEngine(t *testing.T) string {
	t.Helper()
	if engine := os.Getenv("CONTAINER_ENGINE"); engine != "" {
		return engine
	}
	for _, engine := range []string{"podman", "docker"} {
		if _, err := exec.LookPath(engine); err == nil {
			return engine
		}
	}
	t.Fatal("neither podman nor docker is installed: the Dex test needs one of them")
	return ""
}

// freePort returns a TCP port that was free a moment ago.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// startDex runs Dex with one confidential client and one password user and
// waits for its discovery document.
func startDex(ctx context.Context, t *testing.T, engine string, port int, issuer, public string) {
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
	name := fmt.Sprintf("ghmirror-dex-%d", port)
	// Root inside the container: with rootless podman that is the invoking
	// user, who can always read the bind-mounted fixture.
	out, err := exec.CommandContext(ctx, engine, "run", "--detach", "--rm", "--name", name, "--user", "0:0",
		"--publish", fmt.Sprintf("127.0.0.1:%d:5556", port),
		"--volume", file+":/etc/dex/config.yaml:ro,Z",
		dexImage, "dex", "serve", "/etc/dex/config.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("%s run dex: %v\n%s", engine, err, out)
	}
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command(engine, "logs", name).CombinedOutput()
			t.Logf("dex logs:\n%s", logs)
		}
		_ = exec.Command(engine, "rm", "--force", name).Run()
	})
	waitOK(ctx, t, issuer+"/.well-known/openid-configuration")
}

// waitOK polls another process's URL until it answers 200.
func waitOK(ctx context.Context, t *testing.T, url string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	var last string
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			last = resp.Status
		} else {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not answer 200 in time: %s", url, last)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
