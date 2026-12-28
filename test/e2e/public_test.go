//go:build e2e && unix

package e2e

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/test/e2e/relay"
)

// git runs a git client the way a user's would, without their
// configuration, and returns its combined output.
func git(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

type page struct {
	status int
	body   string
	header http.Header
}

func fetchPage(t *testing.T, client *http.Client, req *http.Request) page {
	t.Helper()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return page{status: resp.StatusCode, body: string(body), header: resp.Header}
}

func getPage(t *testing.T, client *http.Client, target string) page {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return fetchPage(t, client, req)
}

var (
	credentialForm = regexp.MustCompile(`action="/auth/credential">\s*<input type="hidden" name="csrf" value="([^"]+)"`)
	credentialText = regexp.MustCompile(`<code>(ghm_[A-Za-z0-9_.-]+)</code>`)
)

// mintCredential creates a clone credential on the page for it, signing the
// browser in on the way if it is not.
func mintCredential(t *testing.T, browser *http.Client, base string) string {
	t.Helper()
	form := getPage(t, browser, base+"/auth/credential")
	csrf := credentialForm.FindStringSubmatch(form.body)
	if csrf == nil {
		t.Fatalf("no credential form:\n%s", form.body)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/auth/credential",
		strings.NewReader(url.Values{"csrf": {csrf[1]}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", base)
	minted := credentialText.FindStringSubmatch(fetchPage(t, browser, req).body)
	if minted == nil {
		t.Fatal("no credential on the page")
	}
	return minted[1]
}

// The real binary, from the outside, as a reader meets it: nothing without
// signing in; sign-in through the identity provider; a clone credential;
// `git clone` over HTTP; and, after upstream rewrites history, the
// discarded tip fetched back by its archive ref. Pushing is refused.
func TestSignInCloneAndRecoverThroughTheBinary(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	up := fakeupstream.New(t)
	gh.ProtectUpstream(up)
	gh.AddInstallation(1, "acme")
	u := up.Create("acme/app")
	u.Commit("main", "one")
	oldTip := u.Commit("main", "two")
	gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	idp := fakeoidc.New(t)

	// Readers come in through a relay: its address is known now, the
	// binary's only once the kernel has given it a port.
	door := relay.New(t)
	addr := door.Addr()
	base := "http://" + addr
	p := serve(t, t.TempDir(),
		"GHM_APP_KEY_FILE="+gh.KeyFile(true), "GHM_GITHUB_API_URL="+gh.URL, "GHM_GITHUB_URL="+up.URL,
		"GHM_PUBLIC_URL="+base, "GHM_POLL_INTERVAL=1s",
		"GHM_OIDC_ISSUER="+idp.URL, "GHM_OIDC_CLIENT_ID="+idp.ClientID, "GHM_OIDC_CLIENT_SECRET_FILE="+idp.ClientSecretFile(t))
	if p.public == "" {
		t.Fatalf("the public listener's address is not logged:\n%s", p.logs.String())
	}
	door.To(p.public)
	remote := func(cred string) string {
		if cred == "" {
			return base + "/acme/app.git"
		}
		return "http://git:" + cred + "@" + addr + "/acme/app.git"
	}
	// until polls the other process for a condition.
	until := func(what string, ok func() bool) {
		t.Helper()
		stop := time.Now().Add(deadline)
		for !ok() {
			if time.Now().After(stop) {
				t.Fatalf("%s did not happen within %v:\n%s", what, deadline, p.logs.String())
			}
			time.Sleep(50 * time.Millisecond) // polling another process
		}
	}

	// Without signing in: a redirect to sign-in for pages, a challenge for
	// git, and no repository content in either.
	noFollow := &http.Client{Timeout: deadline, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, target := range []string{"/", "/acme/app", "/acme/app/-/tree/main", "/acme/app/-/raw/main/file-1.txt", "/-/status"} {
		got := getPage(t, noFollow, base+target)
		if got.status != http.StatusFound || !strings.HasPrefix(got.header.Get("Location"), "/auth/login") || len(got.body) > 200 {
			t.Errorf("anonymous GET %s: %d %q", target, got.status, got.header.Get("Location"))
		}
	}
	if got := getPage(t, noFollow, base+"/acme/app.git/info/refs?service=git-upload-pack"); got.status != http.StatusUnauthorized {
		t.Errorf("anonymous info/refs: %d", got.status)
	}
	if out, err := git(t, "", "ls-remote", remote("")); err == nil {
		t.Fatalf("anonymous ls-remote worked:\n%s", out)
	}

	// Sign in: the front page sends the browser through the identity
	// provider and back.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Timeout: deadline}
	until("the first sync", func() bool {
		return strings.Contains(getPage(t, browser, base+"/acme/app").body, "On <strong>main</strong>")
	})
	front := getPage(t, browser, base+"/")
	if front.status != http.StatusOK || !strings.Contains(front.body, `<a href="/acme/app">acme/app</a>`) || !strings.Contains(front.body, "Ada Lovelace") {
		t.Fatalf("front page after sign-in: %d\n%s", front.status, front.body)
	}
	if status := getPage(t, browser, base+"/-/status"); status.status != http.StatusOK || !strings.Contains(status.body, "Last completed cycle") {
		t.Errorf("status page: %d\n%s", status.status, status.body)
	}

	cred := mintCredential(t, browser, base)

	// Clone over HTTP with it.
	clone := filepath.Join(t.TempDir(), "clone.git")
	if out, err := git(t, "", "clone", "--quiet", "--bare", remote(cred), clone); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	if got, _ := git(t, clone, "rev-parse", "refs/heads/main"); got != oldTip {
		t.Fatalf("cloned main = %q, want %s", got, oldTip)
	}
	if out, err := git(t, "", "ls-remote", remote("ghm_wrong.credential")); err == nil {
		t.Fatalf("ls-remote with a wrong credential worked:\n%s", out)
	}

	// Pushing is refused, whatever the credential.
	out, err := git(t, clone, "push", remote(cred), "refs/heads/main:refs/heads/pushed")
	if err == nil || !strings.Contains(out, "403") {
		t.Fatalf("push: %v\n%s", err, out)
	}

	// Upstream rewrites history; the next cycle archives the old tip, and
	// it comes back by its archive ref.
	newTip := u.ForcePush("main", "rewritten")
	archive := regexp.MustCompile(`(?m)^` + oldTip + `\s+(refs/ghmirror/archive/\d+/heads/main)$`)
	var archiveRef string
	until("the archive ref", func() bool {
		listed, err := git(t, "", "ls-remote", remote(cred))
		if err != nil {
			t.Fatalf("ls-remote: %v\n%s", err, listed)
		}
		if m := archive.FindStringSubmatch(listed); m != nil {
			archiveRef = m[1]
		}
		return archiveRef != "" && strings.Contains(listed, newTip+"\trefs/heads/main")
	})
	fresh := filepath.Join(t.TempDir(), "fresh.git")
	if out, err := git(t, "", "clone", "--quiet", "--bare", remote(cred), fresh); err != nil {
		t.Fatalf("second clone: %v\n%s", err, out)
	}
	if _, err := git(t, fresh, "cat-file", "-e", oldTip+"^{commit}"); err == nil {
		t.Fatal("a plain clone already has the discarded tip")
	}
	if out, err := git(t, fresh, "fetch", "--quiet", remote(cred), archiveRef+":refs/heads/recovered"); err != nil {
		t.Fatalf("fetch %s: %v\n%s", archiveRef, err, out)
	}
	if got, _ := git(t, fresh, "rev-parse", "refs/heads/recovered"); got != oldTip {
		t.Fatalf("recovered = %q, want %s", got, oldTip)
	}
	// The timeline shows the rewrite and how to undo it.
	history := getPage(t, browser, base+"/acme/app/-/history")
	if !strings.Contains(history.body, "change-force") || !strings.Contains(history.body, "git fetch "+base+"/acme/app.git "+archiveRef) {
		t.Errorf("history page:\n%s", history.body)
	}

	for _, secret := range append(gh.Tokens(), cred, strconv.Quote(cred)) {
		if strings.Contains(p.logs.String(), secret) {
			t.Fatal("a token or credential is in the logs")
		}
	}
}
