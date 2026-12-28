//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakemanifest"
)

// manifestRun is one `app-manifest` running in the background of a test.
type manifestRun struct {
	t      *testing.T
	gh     *fakemanifest.Server
	out    string // --out directory
	stdout *syncBuffer
	stderr *syncBuffer
	cancel context.CancelFunc
	exit   chan int
	app    *App
	// start is the path of the page with the form, as printed.
	start string
}

// startManifest runs the command against a fake GitHub. The fake's URL
// comes from the same settings serve uses unless args override it.
func startManifest(t *testing.T, tweak func(*App), args ...string) *manifestRun {
	t.Helper()
	m := &manifestRun{t: t, gh: fakemanifest.New(t), out: t.TempDir(), stdout: newSyncBuffer(), stderr: newSyncBuffer(), exit: make(chan int, 1)}
	environ := []string{"GHM_GITHUB_URL=" + m.gh.URL, "GHM_GITHUB_API_URL=" + m.gh.URL + "/"}
	m.app = newApp(append([]string{"ghmirror", "app-manifest", "--out", m.out}, args...), nil, m.stdout, m.stderr, environ)
	if tweak != nil {
		tweak(m.app)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	t.Cleanup(cancel)
	go func() { m.exit <- m.app.Run(ctx) }()
	return m
}

func (m *manifestRun) wait() int {
	m.t.Helper()
	select {
	case code := <-m.exit:
		return code
	case <-time.After(waitTimeout):
		m.t.Fatalf("app-manifest did not exit:\nstdout: %s\nstderr: %s", m.stdout.String(), m.stderr.String())
		return -1
	}
}

var (
	printedURL = regexp.MustCompile(`(?m)^  (http://127\.0\.0\.1:\d+)(/start/[0-9a-f]{32})$`)
	formAction = regexp.MustCompile(`<form method="post" action="([^"]+)">`)
	formValue  = regexp.MustCompile(`<input type="hidden" name="manifest" value="([^"]+)">`)
)

// localURL waits for the URL the command asks the user to open.
func (m *manifestRun) localURL() string {
	m.t.Helper()
	out := m.stdout.waitFor(m.t, "Waiting for GitHub")
	match := printedURL.FindStringSubmatch(out)
	if match == nil {
		m.t.Fatalf("no URL to open in:\n%s", out)
	}
	m.start = match[2]
	return match[1]
}

// form fetches the page and returns the form's target and manifest.
func (m *manifestRun) form(base string) (action, manifest, page string) {
	m.t.Helper()
	resp, err := http.Get(base + m.start)
	if err != nil {
		m.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	page = string(body)
	a, v := formAction.FindStringSubmatch(page), formValue.FindStringSubmatch(page)
	if resp.StatusCode != http.StatusOK || a == nil || v == nil {
		m.t.Fatalf("GET / = %d:\n%s", resp.StatusCode, page)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "form-action "+m.gh.URL) {
		m.t.Errorf("Content-Security-Policy = %q", csp)
	}
	return html.UnescapeString(a[1]), html.UnescapeString(v[1]), page
}

// submit does what the browser does when the user presses the button and
// confirms on GitHub: post the form, follow the redirect back.
func (m *manifestRun) submit(action, manifest string) (int, string) {
	m.t.Helper()
	resp, err := http.PostForm(action, url.Values{"manifest": {manifest}})
	if err != nil {
		m.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (m *manifestRun) files() (id, key string) {
	return filepath.Join(m.out, AppIDFile), filepath.Join(m.out, AppKeyFile)
}

func (m *manifestRun) assertNothingWritten() {
	m.t.Helper()
	if entries, err := os.ReadDir(m.out); err != nil || len(entries) != 0 {
		m.t.Errorf("--out contains %v (%v), want nothing", entries, err)
	}
}

func TestAppManifestFlow(t *testing.T) {
	for _, org := range []string{"", "acme-corp"} {
		t.Run("org="+org, func(t *testing.T) {
			var args []string
			wantPath := "/settings/apps/new"
			if org != "" {
				args = []string{"--org", org, "--name", "acme mirror"}
				wantPath = "/organizations/acme-corp/settings/apps/new"
			}
			m := startManifest(t, nil, args...)
			base := m.localURL()
			action, manifest, page := m.form(base)

			// A single button, no script.
			if strings.Contains(strings.ToLower(page), "<script") || strings.Count(page, "<button") != 1 || !strings.Contains(page, ">Create GitHub App</button>") {
				t.Errorf("the page is not a single script-free button:\n%s", page)
			}
			target, err := url.Parse(action)
			if err != nil || !strings.HasPrefix(action, m.gh.URL+wantPath+"?state=") || len(target.Query().Get("state")) != 64 {
				t.Fatalf("form action = %q", action)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(manifest), &got); err != nil {
				t.Fatalf("manifest %q: %v", manifest, err)
			}
			name := "ghmirror"
			if org != "" {
				name = "acme mirror"
			}
			want := map[string]any{
				"name":                name,
				"url":                 "https://github.com/justin13888/ghmirror",
				"description":         "Read-only mirror of the repositories this App is installed on (ghmirror).",
				"hook_attributes":     map[string]any{"url": "https://example.com/ghmirror-webhooks-are-not-used", "active": false},
				"redirect_url":        base + "/callback",
				"public":              false,
				"default_permissions": map[string]any{"contents": "read", "metadata": "read"},
				"default_events":      []any{},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("manifest =\n%v\nwant\n%v", got, want)
			}

			code, body := m.submit(action, manifest)
			if code != 200 || !strings.Contains(body, "GitHub App created") {
				t.Fatalf("the browser ended on %d:\n%s", code, body)
			}
			if exit := m.wait(); exit != ExitOK || m.stderr.String() != "" {
				t.Fatalf("exit %d, stderr %q", exit, m.stderr.String())
			}

			apps, subs := m.gh.Apps(), m.gh.Submissions()
			if len(apps) != 1 || len(subs) != 1 || subs[0].Org != org || subs[0].State != target.Query().Get("state") {
				t.Fatalf("GitHub saw %d conversions and submissions %+v", len(apps), subs)
			}
			app := apps[0]
			idFile, keyFile := m.files()
			for file, content := range map[string]string{idFile: strconv.FormatInt(app.ID, 10) + "\n", keyFile: app.PEM} {
				data, err := os.ReadFile(file)
				if err != nil || string(data) != content {
					t.Errorf("%s: %v, %d bytes", file, err, len(data))
				}
				if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("%s mode = %v (%v), want 0600", file, info.Mode().Perm(), err)
				}
			}
			install := app.HTMLURL + "/installations/new"
			out := m.stdout.String()
			for _, want := range []string{
				"App ID:       " + strconv.FormatInt(app.ID, 10), keyFile, idFile, install,
				"GHM_APP_ID=" + strconv.FormatInt(app.ID, 10), "GHM_APP_KEY_FILE=", "ghmirror check",
			} {
				if !strings.Contains(out, want) {
					t.Errorf("stdout lacks %q:\n%s", want, out)
				}
			}
			if !strings.Contains(body, install) {
				t.Errorf("the final page does not link to %s", install)
			}
			// Nothing but the ID and the key is kept or shown.
			for _, secret := range []string{"client-secret", "webhook-secret", "BEGIN RSA PRIVATE KEY"} {
				if strings.Contains(out+body, secret) {
					t.Errorf("%q leaked into the output", secret)
				}
			}
			// The command is done: the local server is gone.
			if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(base, "http://"), time.Second); err == nil {
				_ = conn.Close()
				t.Error("the local server still listens after the command exited")
			}
		})
	}
}

// A redirect whose state is not ours exchanges nothing and does not end the
// flow; the command keeps waiting until it is interrupted.
// The App asks for no more than it is told to.
func TestAppManifestArchivePermissions(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want map[string]string
		text string
	}{
		{[]string{"--issues"}, map[string]string{"contents": "read", "metadata": "read", "issues": "read"}, "contents, issues and metadata"},
		{[]string{"--issues", "--pulls"}, map[string]string{"contents": "read", "metadata": "read", "issues": "read", "pull_requests": "read"}, "contents, issues, pull requests and metadata"},
	} {
		m := startManifest(t, nil, tc.args...)
		_, manifest, page := m.form(m.localURL())
		var got struct {
			Permissions map[string]string `json:"default_permissions"`
		}
		if err := json.Unmarshal([]byte(manifest), &got); err != nil || !reflect.DeepEqual(got.Permissions, tc.want) || !strings.Contains(page, tc.text) {
			t.Errorf("%v: %v, %v\n%s", tc.args, got.Permissions, err, page)
		}
		m.cancel()
		m.wait()
	}
}

func TestAppManifestWrongState(t *testing.T) {
	m := startManifest(t, nil)
	base := m.localURL()
	action, manifest, _ := m.form(base)
	m.gh.RedirectWithState(strings.Repeat("0", 64))
	if code, body := m.submit(action, manifest); code != 400 || !strings.Contains(body, "State mismatch") {
		t.Fatalf("callback with a forged state = %d:\n%s", code, body)
	}
	for _, q := range []string{"", "?code=abc", "?code=abc&state=", "?state=short&code=abc"} {
		resp, err := http.Get(base + "/callback" + q)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET /callback%s = %d, want 400", q, resp.StatusCode)
		}
	}
	// The right state without a code is refused too, and is not "the"
	// callback: the flow is still open afterwards.
	state := regexp.MustCompile(`state=([0-9a-f]{64})`).FindStringSubmatch(action)[1]
	resp, err := http.Get(base + "/callback?state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("callback without a code = %d", resp.StatusCode)
	}
	if len(m.gh.Apps()) != 0 {
		t.Fatal("a code was exchanged for a callback with the wrong state")
	}
	m.assertNothingWritten()

	// Other requests the local server refuses.
	// The page with the state exists only under the token the terminal
	// shows: another local user who finds the port cannot fetch it.
	for path, want := range map[string]int{
		"/": 404, "/start/": 404, "/start": 404, "/start/" + strings.Repeat("0", 32): 404, m.start + "/": 404,
		"/favicon.ico": 404, "/callback/": 404, "/index.html": 404,
	} {
		if resp, err := http.Get(base + path); err != nil || resp.StatusCode != want {
			t.Errorf("GET %s = %v, %v; want %d", path, resp, err, want)
		} else {
			_ = resp.Body.Close()
		}
	}
	if resp, err := http.Post(base+m.start, "text/plain", strings.NewReader("x")); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST to the page = %v, %v", resp, err)
	} else {
		_ = resp.Body.Close()
	}
	// Only GET does anything: a HEAD (a link preview, a prefetch) of the
	// callback, even with the right state, exchanges nothing.
	for _, path := range []string{m.start, "/callback?state=" + state + "&code=abc"} {
		if resp, err := http.Head(base + path); err != nil || resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET" {
			t.Errorf("HEAD %s = %v, %v", path, resp, err)
		} else {
			_ = resp.Body.Close()
		}
	}
	if len(m.gh.Apps()) != 0 {
		t.Fatal("a HEAD request exchanged a code")
	}
	// A request that reached this server under another name (DNS
	// rebinding) does not get the page with the state.
	req, _ := http.NewRequest(http.MethodGet, base+m.start, nil)
	req.Host = "attacker.example"
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("GET / with a foreign Host = %v, %v", resp, err)
	} else {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if strings.Contains(string(body), state) {
			t.Error("the state leaked to a foreign Host")
		}
	}

	m.cancel() // Ctrl-C
	if exit := m.wait(); exit != ExitFailure || !strings.Contains(m.stderr.String(), "app-manifest: interrupted before the GitHub App was created") {
		t.Fatalf("exit %d, stderr %q", exit, m.stderr.String())
	}
	oneLine(t, m.stderr.String())
	m.assertNothingWritten()
}

func TestAppManifestConversionFails(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fakemanifest.Server)
		want  string
	}{
		{"expired code", (*fakemanifest.Server).ExpireCodes, "GitHub refused to exchange the code: 404 Not Found Not Found; the code has expired"},
		{"api outage", func(s *fakemanifest.Server) { s.FailConversions(http.StatusBadGateway) }, "GitHub refused to exchange the code: 502 Bad Gateway Server Error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := startManifest(t, nil)
			tt.setup(m.gh)
			action, manifest, _ := m.form(m.localURL())
			if code, body := m.submit(action, manifest); code != http.StatusBadGateway || !strings.Contains(body, "The GitHub App was not set up") {
				t.Fatalf("the browser ended on %d:\n%s", code, body)
			}
			if exit := m.wait(); exit != ExitFailure || !strings.Contains(m.stderr.String(), tt.want) {
				t.Fatalf("exit %d, stderr %q", exit, m.stderr.String())
			}
			oneLine(t, m.stderr.String())
			m.assertNothingWritten()
		})
	}

	// GitHub unreachable: the error names the API, never the code.
	m := startManifest(t, nil, "--github-api-url", "http://127.0.0.1:1")
	action, manifest, _ := m.form(m.localURL())
	m.submit(action, manifest)
	if exit := m.wait(); exit != ExitFailure {
		t.Fatalf("exit %d", exit)
	}
	if errOut := m.stderr.String(); !strings.Contains(errOut, "exchange the code with GitHub (http://127.0.0.1:1)") || strings.Contains(errOut, "/app-manifests/") {
		t.Fatalf("stderr %q", errOut)
	}
}
