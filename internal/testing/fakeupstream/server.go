// Package fakeupstream is a GitHub-like git remote for tests: bare
// repositories served by the real `git http-backend` over HTTP Basic, with
// hooks to observe credentials and to interfere between protocol steps.
package fakeupstream

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: a test fake on a current Go; httpoxy was fixed in 1.6.3
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// Default credentials a new Server demands.
const (
	DefaultUsername = "x-access-token"
	DefaultPassword = "ghs_fakeupstreamInstallationToken0123456789" //nolint:gosec // G101: a fake token for a fake server
)

// Credential is one HTTP Basic pair a client presented.
type Credential struct {
	Username string
	Password string
}

// Request describes one authenticated request about to be served.
type Request struct {
	// Seq numbers authenticated requests from 1.
	Seq    int
	Method string
	Path   string
	// InfoRefs is true for the ref advertisement / capability GET.
	InfoRefs bool
	// Command is the protocol v2 command of an upload-pack POST
	// ("ls-refs" or "fetch"), empty otherwise.
	Command string
}

// Server serves the repositories under its root directory.
type Server struct {
	// URL is the base URL, without credentials or trailing slash.
	URL string

	tb      testing.TB
	root    string
	git     *gitx.Runner
	backend string
	http    *httptest.Server

	mu        sync.Mutex
	username  string
	password  string
	seen      []Credential
	requests  []Request
	onRequest func(Request)
	stall     *stall
	seq       int
	counter   int
	hits      int
	paths     []string
	redirect  string

	authenticator func(username, password, path string) bool

	lfs lfsServer
}

// New starts a server that requires DefaultUsername / DefaultPassword. It is
// shut down when the test ends.
func New(tb testing.TB) *Server {
	tb.Helper()
	base := tb.TempDir()
	s := &Server{tb: tb, root: filepath.Join(base, "root"), username: DefaultUsername, password: DefaultPassword}
	for _, d := range []string{s.root, filepath.Join(base, "home"), filepath.Join(base, "tmp")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			tb.Fatalf("fakeupstream: %v", err)
		}
	}
	git, err := gitx.New(gitx.Options{Home: filepath.Join(base, "home"), TmpDir: filepath.Join(base, "tmp")})
	if err != nil {
		tb.Fatalf("fakeupstream: %v", err)
	}
	s.git = git
	execPath, err := git.ExecPath(context.Background())
	if err != nil {
		tb.Fatalf("fakeupstream: git --exec-path: %v", err)
	}
	s.backend = filepath.Join(execPath, "git-http-backend")
	if _, err := os.Stat(s.backend); err != nil {
		tb.Fatalf("fakeupstream: git http-backend not found: %v", err)
	}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.http.URL
	tb.Cleanup(func() {
		s.Release()
		s.http.CloseClientConnections()
		s.http.Close()
	})
	return s
}

// SetCredentials changes the pair the server accepts, as a token rotation
// would.
func (s *Server) SetCredentials(username, password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.username, s.password = username, password
}

// SetAuthenticator replaces the fixed credential pair with a function that
// decides per request, given the HTTP Basic pair and the URL path. The fake
// GitHub API installs one so that only the tokens it issued, while they are
// valid and for a repository their installation holds, are accepted. Pass
// nil to go back to the fixed pair.
func (s *Server) SetAuthenticator(fn func(username, password, path string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authenticator = fn
}

// Seen returns every credential presented so far, valid or not.
func (s *Server) Seen() []Credential {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Credential(nil), s.seen...)
}

// Requests returns every authenticated request served so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// OnRequest installs fn, called before each authenticated request reaches
// git. It may mutate repositories (to race with a sync) or block (to act as
// a slow upstream). Pass nil to remove it.
func (s *Server) OnRequest(fn func(Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onRequest = fn
}

// RedirectTo makes the server answer every request with a redirect to the
// same path under base (another server), as a hijacked or misconfigured
// upstream would. An empty base turns it off.
func (s *Server) RedirectTo(base string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redirect = base
}

// Paths returns the URL path of every request received, authenticated or
// not: everything any client ever asked this server about.
func (s *Server) Paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

// Hits is the number of requests received, authenticated or not.
func (s *Server) Hits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, lfsStore) {
		s.lfs.serveObject(w, r)
		return
	}
	user, pass, ok := r.BasicAuth()
	s.mu.Lock()
	s.hits++
	s.paths = append(s.paths, r.URL.Path)
	if ok {
		s.seen = append(s.seen, Credential{Username: user, Password: pass})
	}
	if s.redirect != "" {
		target := s.redirect + r.URL.RequestURI()
		s.mu.Unlock()
		http.Redirect(w, r, target, http.StatusTemporaryRedirect) //nolint:gosec // G710: redirecting is what this fake is for
		return
	}
	authorised := ok && user == s.username && pass == s.password
	check := s.authenticator
	s.mu.Unlock()
	if check != nil {
		authorised = ok && check(user, pass, r.URL.Path)
	}
	if !authorised {
		w.Header().Set("WWW-Authenticate", `Basic realm="fakeupstream"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	// Buffer the body: it lets the hook see the v2 command and gives CGI a
	// Content-Length even when git chose chunked encoding.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil

	req := Request{
		Method:   r.Method,
		Path:     r.URL.Path,
		InfoRefs: r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs"),
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
		req.Command = v2Command(body, r.Header.Get("Content-Encoding"))
	}
	s.mu.Lock()
	s.seq++
	req.Seq = s.seq
	s.requests = append(s.requests, req)
	hook := s.onRequest
	st := s.stall
	s.mu.Unlock()
	if hook != nil {
		hook(req)
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, lfsBatchSuffix) {
		s.lfs.serveBatch(w, r, body)
		return
	}

	out := w
	if st != nil && req.Command == "fetch" {
		out = &stallWriter{ResponseWriter: w, st: st, ctx: r.Context()}
	}
	h := &cgi.Handler{
		Path: s.backend,
		Dir:  s.root,
		Env: []string{
			"GIT_PROJECT_ROOT=" + s.root,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_PROTOCOL=" + r.Header.Get("Git-Protocol"),
		},
		InheritEnv: []string{"PATH"},
		Stderr:     io.Discard,
	}
	h.ServeHTTP(out, r)
}

// v2Command extracts "command=<name>" from a protocol v2 request body.
func v2Command(body []byte, encoding string) string {
	if encoding == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return ""
		}
		plain, err := io.ReadAll(zr)
		if err != nil {
			return ""
		}
		body = plain
	}
	const key = "command="
	i := bytes.Index(body, []byte(key))
	if i < 0 {
		return ""
	}
	rest := body[i+len(key):]
	for _, name := range []string{"ls-refs", "fetch", "object-info"} {
		if bytes.HasPrefix(rest, []byte(name)) {
			return name
		}
	}
	return ""
}
