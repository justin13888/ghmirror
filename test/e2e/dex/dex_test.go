//go:build e2e_dex && unix

// Package dex checks OIDC interoperability with a real provider: the real
// ghmirror binary signs a user in against Dex running in a container.
// `mise run e2e:dex` runs it; it needs podman or docker.
package dex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/test/e2e/relay"
	"github.com/justin13888/ghmirror/test/e2e/signin"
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
	engine := containerEngine(t)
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
	waitOK(ctx, t, issuer+"/.well-known/openid-configuration")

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
	logs := &records{}
	serve := exec.Command(bin, "serve")
	serve.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GHM_DATA_DIR=" + filepath.Join(dir, "data"),
		"GHM_APP_ID=" + strconv.Itoa(fakegithub.AppID),
		"GHM_APP_KEY_FILE=" + gh.KeyFile(false),
		"GHM_GITHUB_API_URL=" + gh.URL,
		"GHM_PUBLIC_URL=" + public,
		"GHM_HTTP_ADDR=127.0.0.1:0",
		"GHM_OPS_ADDR=127.0.0.1:0",
		"GHM_OIDC_ISSUER=" + issuer,
		"GHM_OIDC_CLIENT_ID=" + clientID,
		"GHM_OIDC_CLIENT_SECRET_FILE=" + secretFile,
	}
	serve.Stderr = logs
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
	// The addresses the kernel gave it are in its own log.
	opsAddr := logs.addr(ctx, t, "ops server listening")
	door.To(logs.addr(ctx, t, "http server listening"))
	waitOK(ctx, t, "http://"+opsAddr+"/readyz")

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

// dexImage is the image of the Containerfile next to this test, pinned by
// tag and digest and kept current by Dependabot.
func dexImage(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("Containerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^FROM (\S+:\S+@sha256:[a-f0-9]{64})$`).FindSubmatch(body)
	if m == nil {
		t.Fatal("Containerfile has no FROM line pinned by tag and digest")
	}
	return string(m[1])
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

// records collects the JSON log lines ghmirror writes to stderr.
type records struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *records) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *records) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// addr waits for the log record with the message and returns its "addr":
// the address a listener was bound to.
func (r *records) addr(ctx context.Context, t *testing.T, msg string) string {
	t.Helper()
	for {
		for line := range strings.SplitSeq(r.String(), "\n") {
			var rec struct {
				Msg  string `json:"msg"`
				Addr string `json:"addr"`
			}
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Msg == msg && rec.Addr != "" {
				return rec.Addr
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no log record %q in time:\n%s", msg, r.String())
		case <-time.After(50 * time.Millisecond): // polling another process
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
	name := fmt.Sprintf("ghmirror-dex-%d-%d", os.Getpid(), time.Now().UnixNano())
	// Root inside the container: with rootless podman that is the invoking
	// user, who can always read the bind-mounted fixture.
	out, err := exec.CommandContext(ctx, engine, "run", "--detach", "--rm", "--name", name, "--user", "0:0",
		"--publish", "127.0.0.1::5556", // any free host port
		"--volume", file+":/etc/dex/config.yaml:ro,Z",
		dexImage(t), "dex", "serve", "/etc/dex/config.yaml").CombinedOutput()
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
	// "127.0.0.1:43211"; docker may add a line per address family.
	out, err = exec.CommandContext(ctx, engine, "port", name, "5556/tcp").Output()
	if err != nil {
		t.Fatalf("%s port %s: %v", engine, name, err)
	}
	addr, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if _, _, err := net.SplitHostPort(addr); err != nil {
		t.Fatalf("%s port %s answered %q: %v", engine, name, out, err)
	}
	return addr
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
