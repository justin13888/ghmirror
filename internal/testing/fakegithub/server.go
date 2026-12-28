// Package fakegithub is an in-process GitHub API for tests: the endpoints
// the App client uses, with real JWT verification, tokens that
// expire and can be revoked, pagination, and injectable faults. Its tokens
// can be made the only credentials a fakeupstream.Server accepts.
package fakegithub

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// AppID is the App every Server knows.
const AppID = 4242

// RateLimitRemaining is the quota every successful response reports.
const RateLimitRemaining = 4321

// key is generated once per test binary: RSA key generation is slow under
// the race detector.
var key = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

// Server is the fake API.
type Server struct {
	// URL is the API base URL.
	URL string

	tb    testing.TB
	clock clock.Clock
	key   *rsa.PrivateKey
	http  *httptest.Server

	mu       sync.Mutex
	installs map[int64]*installation
	order    []int64
	tokens   map[string]*issuedToken
	issued   []string
	lifetime time.Duration
	faults   []*Fault
	calls    []Call
	badJWTs  int
	// contents are the issues, pull requests and releases by repository ID;
	// storage is where release assets are downloaded from.
	contents map[int64]*contents
	storage  *httptest.Server
	// renamed maps the names repositories had before UpdateRepo, in lower
	// case, to their IDs.
	renamed map[string]int64
	// quota is what SetQuota set.
	quota http.Header
}

// New starts a server that tells time by clk, which must be the clock the
// client under test uses: JWT claims and token expiry are checked against
// it. It is shut down when the test ends.
func New(tb testing.TB, clk clock.Clock) *Server {
	tb.Helper()
	k, err := key()
	if err != nil {
		tb.Fatalf("fakegithub: generate key: %v", err)
	}
	s := &Server{
		tb: tb, clock: clk, key: k, lifetime: time.Hour,
		installs: map[int64]*installation{}, tokens: map[string]*issuedToken{}, renamed: map[string]int64{},
	}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.http.URL
	s.storage = httptest.NewServer(http.HandlerFunc(s.serveStorage))
	tb.Cleanup(s.storage.Close)
	tb.Cleanup(func() {
		s.http.CloseClientConnections()
		s.http.Close()
	})
	return s
}

// Key is the App's private key.
func (s *Server) Key() *rsa.PrivateKey { return s.key }

// KeyFile writes the App's private key as a PEM file and returns its path;
// pkcs8 selects the "PRIVATE KEY" form instead of GitHub's PKCS#1.
func (s *Server) KeyFile(pkcs8 bool) string {
	s.tb.Helper()
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(s.key)}
	if pkcs8 {
		der, err := x509.MarshalPKCS8PrivateKey(s.key)
		if err != nil {
			s.tb.Fatalf("fakegithub: %v", err)
		}
		block = &pem.Block{Type: "PRIVATE KEY", Bytes: der}
	}
	path := filepath.Join(s.tb.TempDir(), "app.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		s.tb.Fatalf("fakegithub: %v", err)
	}
	return path
}

// ProtectUpstream makes the tokens this server issues the only credentials
// the git upstream accepts, and only for repositories their installation
// holds: an expired, revoked or foreign token gets 401 there.
func (s *Server) ProtectUpstream(up *fakeupstream.Server) {
	up.SetAuthenticator(s.Authorized)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// statusRecorder notes the status a handler answered with.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	endpoint, installID := route(r)
	page := queryInt(r, "page", 1)
	rec := &statusRecorder{ResponseWriter: w}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, Call{Endpoint: endpoint, Page: page, Status: rec.status})
	}()
	if endpoint == Repositories || strings.HasPrefix(endpoint, OneRepo) {
		s.mu.Lock()
		if t, ok := s.tokens[bearer(r)]; ok {
			installID = t.installation
		}
		s.mu.Unlock()
	}
	f := s.fault(endpoint, page, installID)
	if f.interrupt(w, r) {
		if f.Status != 0 {
			rec.status = f.Status
		}
		return
	}
	s.reportQuota(rec.Header())
	switch endpoint {
	case App:
		s.app(rec, r, f)
	case Installations:
		s.listInstallations(rec, r, page, f)
	case AccessTokens:
		s.createToken(rec, r, installID)
	case Repositories:
		s.listRepositories(rec, r, page, f)
	case "unknown":
		writeJSON(rec, http.StatusNotFound, map[string]string{"message": "Not Found"})
	default:
		s.archive(rec, r, page)
	}
}

// route maps a request to its endpoint template.
func route(r *http.Request) (endpoint string, installationID int64) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == App:
		return App, 0
	case r.Method == http.MethodGet && path == Installations:
		return Installations, 0
	case r.Method == http.MethodGet && path == Repositories:
		return Repositories, 0
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/app/installations/") && strings.HasSuffix(path, "/access_tokens"):
		idText := strings.TrimSuffix(strings.TrimPrefix(path, "/app/installations/"), "/access_tokens")
		if id, err := strconv.ParseInt(idText, 10, 64); err == nil {
			return AccessTokens, id
		}
	}
	if endpoint, _, _ := archiveRoute(r); endpoint != "" {
		return endpoint, 0
	}
	return "unknown", 0
}

func queryInt(r *http.Request, name string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func bearer(r *http.Request) string {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return tok
}

// checkJWT verifies the App JWT as GitHub does: RS256 by the App's key,
// issued by the App, iat not in the future, exp ahead but no more than ten
// minutes.
func (s *Server) checkJWT(r *http.Request) error {
	parts := strings.Split(bearer(r), ".")
	if len(parts) != 3 {
		return errors.New("not a JWT")
	}
	enc := base64.RawURLEncoding
	var header struct {
		Alg string `json:"alg"`
	}
	var claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	for i, v := range []any{&header, &claims} {
		raw, err := enc.DecodeString(parts[i])
		if err != nil {
			return errors.New("malformed JWT")
		}
		if err := json.Unmarshal(raw, v); err != nil {
			return errors.New("malformed JWT")
		}
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil || header.Alg != "RS256" {
		return errors.New("JWT is not RS256")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&s.key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		return errors.New("JWT signature does not verify")
	}
	now := s.clock.Now().Unix()
	switch {
	case claims.Iss != strconv.Itoa(AppID):
		return errors.New("JWT issuer is not the App")
	case claims.Iat > now:
		return errors.New("JWT iat is in the future")
	case claims.Exp <= now:
		return errors.New("JWT has expired")
	case claims.Exp > now+600:
		return errors.New("JWT exp is more than 10 minutes ahead")
	}
	return nil
}

func (s *Server) requireJWT(w http.ResponseWriter, r *http.Request) bool {
	err := s.checkJWT(r)
	if err == nil {
		return true
	}
	s.mu.Lock()
	s.badJWTs++
	s.mu.Unlock()
	writeJSON(w, http.StatusUnauthorized, map[string]string{"message": err.Error()})
	return false
}

// pageOf returns the slice of items a page holds and, like GitHub, names
// the next page in a Link header when there is one.
func pageOf[T any](w http.ResponseWriter, items []T, r *http.Request, page int) []T {
	per := queryInt(r, "per_page", 30)
	start := min((page-1)*per, len(items))
	end := min(start+per, len(items))
	if end < len(items) {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(page+1))
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next"`, r.Host, r.URL.Path, q.Encode()))
	}
	return items[start:end]
}

// app answers GET /app.
func (s *Server) app(w http.ResponseWriter, r *http.Request, f *Fault) {
	if !s.requireJWT(w, r) {
		return
	}
	s.mu.Lock()
	count := len(s.order)
	s.mu.Unlock()
	if f != nil {
		count += f.TotalCountDelta
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": AppID, "slug": "ghmirror-fake", "installations_count": count})
}

func (s *Server) listInstallations(w http.ResponseWriter, r *http.Request, page int, f *Fault) {
	if !s.requireJWT(w, r) {
		return
	}
	type account struct {
		Login string `json:"login"`
	}
	type item struct {
		ID          int64      `json:"id"`
		Account     account    `json:"account"`
		SuspendedAt *time.Time `json:"suspended_at"`

		Permissions map[string]string `json:"permissions"`
	}
	s.mu.Lock()
	all := make([]item, 0, len(s.order))
	for _, id := range s.order {
		inst := s.installs[id]
		it := item{ID: id, Account: account{Login: inst.account}, Permissions: inst.permissions()}
		if !inst.suspendedAt.IsZero() {
			at := inst.suspendedAt
			it.SuspendedAt = &at
		}
		all = append(all, it)
	}
	s.mu.Unlock()
	items := pageOf(w, all, r, page)
	if f != nil {
		items = items[:max(len(items)-f.OmitLast, 0)]
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request, installationID int64) {
	if !s.requireJWT(w, r) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, ok := s.installs[installationID]
	switch {
	case !ok:
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	case !inst.suspendedAt.IsZero():
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "This installation has been suspended"})
		return
	}
	random := make([]byte, 12)
	if _, err := rand.Read(random); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "rand"})
		return
	}
	tok := fmt.Sprintf("ghs_fake%dx%s", len(s.issued)+1, hex.EncodeToString(random))
	expires := s.clock.Now().Add(s.lifetime).UTC().Truncate(time.Second)
	s.tokens[tok] = &issuedToken{installation: installationID, expires: expires}
	s.issued = append(s.issued, tok)
	writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "expires_at": expires})
}

func (s *Server) listRepositories(w http.ResponseWriter, r *http.Request, page int, f *Fault) {
	type item struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
		Archived bool   `json:"archived"`
		Fork     bool   `json:"fork"`
	}
	s.mu.Lock()
	inst, ok := s.tokenInstallation(bearer(r))
	var all []item
	if ok {
		for _, repo := range inst.repos {
			all = append(all, item(repo))
		}
	}
	s.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	total := len(all)
	items := pageOf(w, all, r, page)
	if f != nil {
		total += f.TotalCountDelta
		items = items[:max(len(items)-f.OmitLast, 0)]
	}
	if items == nil {
		items = []item{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"total_count": total, "repositories": items})
}
