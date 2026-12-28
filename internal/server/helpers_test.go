package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

// TestMain lets the test binary double as the askpass helper the sync
// engine hands upstream credentials through.
func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

// specCSP is the policy docs/spec/07-http.md promises, spelled out: the
// tests must not follow the constant if it is ever loosened.
const specCSP = "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'"

// secret is in the mirrored repository's file contents, file names, commit
// messages and a branch name. A response to an unauthenticated request must
// never contain it.
const secret = "TOPSECRET-7f3a"

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type env struct {
	*fixture.Env
	t     *testing.T
	up    *fakeupstream.Repo
	idp   *fakeoidc.Provider
	srv   *Server
	http  *httptest.Server
	logs  *lockedBuffer
	spans *tracetest.InMemoryExporter
	trace *obs.Tracing
	// first and tip are the commits of main.
	first, tip string
	// lfs is the storage of a newLFSEnv.
	lfs *lfs.Dir
}

// newEnv serves one mirrored repository, "Acme/Widget" (ID 1), behind a
// fake identity provider, on a real listener.
func newEnv(t *testing.T, mutate ...func(*Options)) *env {
	t.Helper()
	t.Parallel()
	e := &env{Env: fixture.New(t), t: t, idp: fakeoidc.New(t), logs: &lockedBuffer{}, spans: tracetest.NewInMemoryExporter()}
	e.idp.SetNow(e.Clock.Now)
	e.idp.SetClientSecret(fakeoidc.DefaultClientSecret)
	e.up = e.Add(1, "Acme/Widget")
	e.first = fixture.CommitFiles(e.up, "main", "first "+secret, map[string]string{"old.txt": secret + " old\n"})
	e.tip = fixture.CommitFiles(e.up, "main", "second "+secret, map[string]string{
		"README.md":         "# " + secret + "\n",
		"src/main.go":       "package main // " + secret + "\n",
		secret + "-file.md": "named\n",
	})
	e.up.SetRef("refs/heads/"+secret+"-branch", e.first)
	e.up.Tag("v1", e.first)
	e.Sync(1, e.up)

	key, err := e.Layout.SessionKey()
	if err != nil {
		t.Fatal(err)
	}
	e.trace = obs.NewTracing(e.spans, "test")
	t.Cleanup(func() { _ = e.trace.Shutdown(context.Background()) })
	// The public URL has to be known before the server exists: it is the
	// OIDC redirect target and the origin POSTs are checked against.
	e.http = httptest.NewUnstartedServer(nil)
	publicURL := "http://" + e.http.Listener.Addr().String()
	e.seedArchive()
	opts := Options{
		Archive: archive.NewDir(e.Layout.Archive, e.Layout.Tmp), PublicURL: publicURL, OIDCIssuer: e.idp.URL, OIDCClientID: e.idp.ClientID, OIDCClientSecret: fakeoidc.DefaultClientSecret, SessionKey: key,
		State: e.State, Mirror: e.Mirror, Git: e.Git, Clock: e.Clock,
		Logger: obs.NewLogger(e.logs, slog.LevelDebug), Metrics: e.Metrics, Tracer: e.trace.Tracer(),
	}
	for _, m := range mutate {
		m(&opts)
	}
	e.srv, err = New(opts)
	if err != nil {
		t.Fatal(err)
	}
	e.http.Config = NewHTTPServer("", e.srv, nil)
	e.http.Start()
	t.Cleanup(func() {
		e.http.CloseClientConnections()
		e.http.Close()
	})
	return e
}

// browser is an HTTP client with a cookie jar.
type browser struct {
	t      *testing.T
	base   string
	client *http.Client
}

func (e *env) browser() *browser {
	e.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return &browser{t: e.t, base: e.http.URL, client: &http.Client{Jar: jar}}
}

// page is a response read to the end.
type page struct {
	Status int
	Header http.Header
	Body   string
	// URL is where the client ended up after redirects.
	URL *url.URL
}

func (b *browser) do(req *http.Request) page {
	b.t.Helper()
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return page{Status: resp.StatusCode, Header: resp.Header, Body: string(body), URL: resp.Request.URL}
}

func (b *browser) get(target string) page {
	b.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, b.base+target, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	return b.do(req)
}

func (b *browser) post(target string, form url.Values) page {
	b.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, b.base+target, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", b.base)
	return b.do(req)
}

// cookie returns the value of the browser's cookie with the given name.
func (b *browser) cookie(name string) string {
	b.t.Helper()
	u, err := url.Parse(b.base)
	if err != nil {
		b.t.Fatal(err)
	}
	for _, c := range b.client.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

var (
	csrfField  = regexp.MustCompile(`action="([^"]+)">(?:\s|<span[^>]*>[^<]*</span>)*<input type="hidden" name="csrf" value="([^"]+)"`)
	credential = regexp.MustCompile(`<code>(ghm_[A-Za-z0-9_.-]+)</code>`)
)

// csrf finds the token of the form on the page that posts to action.
func (b *browser) csrf(p page, action string) string {
	b.t.Helper()
	for _, m := range csrfField.FindAllStringSubmatch(p.Body, -1) {
		if m[1] == action {
			return m[2]
		}
	}
	b.t.Fatalf("no form posting to %s on the page:\n%s", action, p.Body)
	return ""
}

// signIn opens the front page and follows the redirects through the
// identity provider and back.
func (e *env) signIn() *browser {
	e.t.Helper()
	b := e.browser()
	if p := b.get("/"); p.Status != http.StatusOK || p.URL.Path != "/" {
		e.t.Fatalf("sign-in ended at %s with %d:\n%s", p.URL, p.Status, p.Body)
	}
	return b
}

// mint creates a clone credential the way a signed-in user does.
func (b *browser) mint() string {
	b.t.Helper()
	form := b.get("/auth/credential")
	p := b.post("/auth/credential", url.Values{"csrf": {b.csrf(form, "/auth/credential")}})
	m := credential.FindStringSubmatch(p.Body)
	if p.Status != http.StatusOK || m == nil {
		b.t.Fatalf("minting a credential: %d\n%s", p.Status, p.Body)
	}
	return m[1]
}

// cloneURL is the repository URL with the credential as the password.
func (e *env) cloneURL(repo, cred string) string {
	u, err := url.Parse(e.http.URL)
	if err != nil {
		e.t.Fatal(err)
	}
	if cred != "" {
		u.User = url.UserPassword("git", cred)
	}
	return u.String() + "/" + repo
}

// git runs a git client command, in dir when set, with a protocol version.
func (e *env) git(dir, version string, args ...string) (string, error) {
	e.t.Helper()
	res, err := e.Git.Run(context.Background(), gitx.Cmd{
		Dir: dir, Args: args, Config: []string{"protocol.version=" + version},
	})
	return strings.TrimSpace(string(res.Stdout)), err
}

func (e *env) mustGit(dir, version string, args ...string) string {
	e.t.Helper()
	out, err := e.git(dir, version, args...)
	if err != nil {
		e.t.Fatalf("git %s: %v", args[0], err)
	}
	return out
}

// scratch makes an empty bare repository to fetch into.
func (e *env) scratch() string {
	e.t.Helper()
	dir := filepath.Join(e.t.TempDir(), "scratch.git")
	e.mustGit("", "2", "init", "--quiet", "--bare", dir)
	return dir
}

// raw sends one request with exactly the given headers: no jar, no
// redirects followed.
func (e *env) raw(method, target string, header map[string]string) page {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, e.http.URL+target, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	b := &browser{t: e.t, base: e.http.URL, client: client}
	return b.do(req)
}
