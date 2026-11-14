// Command fakes serves the test doubles of internal/testing over the
// network, for end-to-end tests where ghmirror runs in a container or a
// cluster and cannot share a process with them. It is test tooling and is
// never part of the ghmirror image.
//
//	:8080  the fake GitHub REST API   (GHM_GITHUB_API_URL)
//	:8081  the fake git upstream      (GHM_GITHUB_URL)
//	:8082  admin: the App's credentials, the upstream's request log, and a
//	       way to push a commit upstream
//	:8083  the fake OpenID Connect provider (GHM_OIDC_ISSUER), which signs
//	       "Ada Lovelace" in without asking
//
// It seeds one installation ("acme") holding acme/app, acme/lib and
// acme/secret-plans, each with two commits on main.
package main

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// seed is what the fakes hold at start: repository ID by full name.
var seed = map[string]int64{"acme/app": 10, "acme/lib": 11, "acme/secret-plans": 12}

func main() {
	api := flag.String("api", ":8080", "listen address of the fake GitHub API")
	git := flag.String("git", ":8081", "listen address of the fake git upstream")
	admin := flag.String("admin", ":8082", "listen address of the admin endpoints")
	oidc := flag.String("oidc", ":8083", "listen address of the fake OIDC provider")
	issuer := flag.String("oidc-issuer", "http://127.0.0.1:8083",
		"the URL ghmirror and the browser reach the OIDC provider at; it becomes the issuer")
	clientSecret := flag.String("oidc-client-secret", "", "demand this client secret at the token endpoint (empty: a public client)")
	flag.Parse()

	h := &host{}
	gh := fakegithub.New(h, clock.System{})
	up := fakeupstream.New(h)
	gh.ProtectUpstream(up)
	gh.AddInstallation(1, "acme")
	repos := map[string]*fakeupstream.Repo{}
	for name, id := range seed {
		r := up.Create(name)
		r.Commit("main", "one")
		r.Commit("main", "two")
		gh.AddRepo(1, fakegithub.Repo{ID: id, FullName: name})
		repos[name] = r
	}

	idp := fakeoidc.New(h)
	idp.SetClientSecret(*clientSecret)
	backend := idp.URL
	// Everything the provider says about itself (discovery, the `iss` of
	// its tokens) uses URL, so it has to be the address it is reached at
	// through the proxy below. Nothing has been served yet.
	idp.URL = strings.TrimSuffix(*issuer, "/")

	errs := make(chan error, 4)
	listen := func(addr string, handler http.Handler) {
		srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		go func() { errs <- srv.ListenAndServe() }()
	}
	listen(*api, proxy(gh.URL))
	listen(*git, proxy(up.URL))
	listen(*admin, adminMux(gh, up, repos))
	listen(*oidc, proxy(backend))
	log.Printf("fakes: api %s, git %s, admin %s, oidc %s (issuer %s, client %s)", *api, *git, *admin, *oidc, idp.URL, idp.ClientID)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errs:
		h.cleanup()
		log.Fatalf("fakes: %v", err)
	case <-stop:
		h.cleanup()
	}
}

// proxy forwards to a fake that listens on loopback only.
func proxy(target string) http.Handler {
	u, err := url.Parse(target)
	if err != nil {
		log.Fatalf("fakes: %v", err)
	}
	p := httputil.NewSingleHostReverseProxy(u)
	p.FlushInterval = -1 // git's smart HTTP streams
	return p
}

func adminMux(gh *fakegithub.Server, up *fakeupstream.Server, repos map[string]*fakeupstream.Repo) http.Handler {
	var mu sync.Mutex // the upstream repository helpers are not concurrent
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /app-id", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, strconv.Itoa(fakegithub.AppID))
	})
	mux.HandleFunc("GET /app-key.pem", func(w http.ResponseWriter, _ *http.Request) {
		block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(gh.Key())}
		_, _ = w.Write(pem.EncodeToMemory(block))
	})
	// The authenticated requests the git upstream served: a clone or a
	// fetch shows up as an upload-pack POST with command "fetch".
	mux.HandleFunc("GET /requests", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(up.Requests())
	})
	mux.HandleFunc("POST /commit", func(w http.ResponseWriter, r *http.Request) {
		repo, ok := repos[r.URL.Query().Get("repo")]
		if !ok {
			http.Error(w, "unknown repo", http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprintln(w, repo.Commit("main", "pushed by the test"))
	})
	return mux
}

// host stands in for the *testing.T the fakes are written against: a
// failure ends the process, and cleanups run at exit. testing.TB has an
// unexported method, so it can only be satisfied by embedding it; the
// embedded value is nil and only the methods below are ever called.
type host struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
}

func (h *host) Helper() {}

func (h *host) Fatalf(format string, args ...any) {
	log.Fatalf(format, args...)
}

func (h *host) Errorf(format string, args ...any) {
	log.Printf(format, args...)
}

func (h *host) Logf(format string, args ...any) {
	log.Printf(format, args...)
}

func (h *host) Cleanup(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cleanups = append(h.cleanups, fn)
}

func (h *host) TempDir() string {
	dir, err := os.MkdirTemp("", "fakes-*")
	if err != nil {
		log.Fatalf("fakes: %v", err)
	}
	h.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (h *host) cleanup() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.cleanups) - 1; i >= 0; i-- {
		h.cleanups[i]()
	}
	h.cleanups = nil
}
