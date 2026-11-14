// Package fakemanifest is a fake of the two GitHub endpoints of the App
// manifest flow, for tests of `ghmirror app-manifest`: the web page a
// manifest is posted to (which, unlike GitHub, confirms at once and
// redirects straight back) and the API call that exchanges the resulting
// code for the App's credentials.
package fakemanifest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// Submission is one manifest posted to the "new App" page.
type Submission struct {
	// Org is the organization in the path; "" for a user-owned App.
	Org string
	// State is the state query parameter the form carried.
	State string
	// Manifest is the posted JSON, decoded.
	Manifest map[string]any
}

// App is what a successful conversion returned.
type App struct {
	ID      int64
	Slug    string
	HTMLURL string
	PEM     string
}

// Server serves both the web and the API side from one base URL: use URL as
// the GitHub URL and as the GitHub API URL.
type Server struct {
	// URL is the base URL, without a trailing slash.
	URL string

	mu          sync.Mutex
	submissions []Submission
	codes       map[string]Submission // issued and not yet exchanged
	apps        []App
	nextID      int64
	failStatus  int
	expire      bool
	redirectAs  string
	fixedID     int64
	pem         string
}

var (
	keyOnce sync.Once
	keyPEM  string
	errKey  error
)

// testKey generates one RSA key per test binary, in the PKCS #1 form GitHub
// returns.
func testKey() (string, error) {
	keyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			errKey = err
			return
		}
		keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	})
	return keyPEM, errKey
}

// New starts the fake; it is shut down when the test ends.
func New(tb testing.TB) *Server {
	tb.Helper()
	key, err := testKey()
	if err != nil {
		tb.Fatalf("fakemanifest: generate key: %v", err)
	}
	s := &Server{codes: map[string]Submission{}, nextID: 424200, pem: key}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /settings/apps/new", s.newApp)
	mux.HandleFunc("POST /organizations/{org}/settings/apps/new", s.newApp)
	mux.HandleFunc("POST /app-manifests/{code}/conversions", s.convert)
	srv := httptest.NewServer(mux)
	tb.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// FailConversions makes every code exchange answer with the given HTTP
// status (0 turns it off), as an API outage would.
func (s *Server) FailConversions(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failStatus = status
}

// ExpireCodes makes every code be expired by the time it is exchanged: the
// exchange answers 404, as GitHub does after an hour.
func (s *Server) ExpireCodes() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire = true
}

// RedirectWithState makes the redirect back carry this state instead of the
// one the form sent, as a forged callback would. "" turns it off.
func (s *Server) RedirectWithState(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redirectAs = state
}

// IssueApp makes every conversion from now on return this App ID and private
// key (PEM) instead of generated ones: the credentials of an App that another
// fake, such as fakegithub, accepts.
func (s *Server) IssueApp(id int64, keyPEM string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fixedID, s.pem = id, keyPEM
}

// Submissions returns every manifest posted so far.
func (s *Server) Submissions() []Submission {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Submission(nil), s.submissions...)
}

// Apps returns the Apps created by successful conversions.
func (s *Server) Apps() []App {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]App(nil), s.apps...)
}

// newApp receives the manifest form. It validates what GitHub validates,
// then redirects to the manifest's redirect_url with a code and the state.
func (s *Server) newApp(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var manifest map[string]any
	if err := json.Unmarshal([]byte(r.PostForm.Get("manifest")), &manifest); err != nil {
		http.Error(w, "manifest is not JSON", http.StatusUnprocessableEntity)
		return
	}
	redirect, _ := manifest["redirect_url"].(string)
	target, err := url.Parse(redirect)
	if err != nil || target.Host == "" {
		http.Error(w, "manifest has no usable redirect_url", http.StatusUnprocessableEntity)
		return
	}
	for _, field := range []string{"name", "url"} {
		if v, _ := manifest[field].(string); v == "" {
			http.Error(w, "manifest lacks "+field, http.StatusUnprocessableEntity)
			return
		}
	}
	if hook, ok := manifest["hook_attributes"].(map[string]any); ok {
		if u, _ := hook["url"].(string); !strings.HasPrefix(u, "https://") {
			http.Error(w, "hook_attributes.url must be an https URL", http.StatusUnprocessableEntity)
			return
		}
	}
	var raw [20]byte
	if _, err := rand.Read(raw[:]); err != nil {
		http.Error(w, "no entropy", http.StatusInternalServerError)
		return
	}
	code := hex.EncodeToString(raw[:])
	sub := Submission{Org: r.PathValue("org"), State: r.URL.Query().Get("state"), Manifest: manifest}

	s.mu.Lock()
	s.submissions = append(s.submissions, sub)
	s.codes[code] = sub
	state := sub.State
	if s.redirectAs != "" {
		state = s.redirectAs
	}
	s.mu.Unlock()

	q := target.Query()
	q.Set("code", code)
	q.Set("state", state)
	target.RawQuery = q.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// convert exchanges a code, once.
func (s *Server) convert(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if s.failStatus != 0 {
		w.WriteHeader(s.failStatus)
		_, _ = fmt.Fprint(w, `{"message":"Server Error"}`)
		return
	}
	code := r.PathValue("code")
	sub, ok := s.codes[code]
	delete(s.codes, code) // single use, expired or not
	if !ok || s.expire {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"message":"Not Found","documentation_url":"https://docs.github.com/rest"}`)
		return
	}
	s.nextID++
	name, _ := sub.Manifest["name"].(string)
	slug := strings.ToLower(strings.ReplaceAll(name, " ", "-"))
	owner := "octocat"
	if sub.Org != "" {
		owner = sub.Org
	}
	id := s.nextID
	if s.fixedID != 0 {
		id = s.fixedID
	}
	app := App{ID: id, Slug: slug, HTMLURL: s.URL + "/apps/" + slug, PEM: s.pem}
	s.apps = append(s.apps, app)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":             app.ID,
		"slug":           app.Slug,
		"name":           name,
		"html_url":       app.HTMLURL,
		"owner":          map[string]any{"login": owner},
		"pem":            app.PEM,
		"client_id":      "Iv1.fakemanifestclientid",
		"client_secret":  "fakemanifest-client-secret-must-not-be-stored",
		"webhook_secret": "fakemanifest-webhook-secret-must-not-be-stored",
	})
}
