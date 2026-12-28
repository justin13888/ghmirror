package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/web"
)

// example is one concrete request for a route template.
type example struct{ method, target string }

// examples gives every template of the route table requests that hit it.
// The acceptance tests run over these, so a route added to the table
// without an example here fails TestRouteTable, and with one it is
// exercised without authentication.
func examples(e *env) map[string][]example {
	get := func(targets ...string) []example {
		out := make([]example, len(targets))
		for i, target := range targets {
			out[i] = example{http.MethodGet, target}
		}
		return out
	}
	return map[string][]example{
		"/auth/login":       get("/auth/login"),
		"/auth/callback":    get("/auth/callback"),
		"/auth/logout":      {{http.MethodPost, "/auth/logout"}},
		"/auth/credential":  get("/auth/credential"),
		"/static/style.css": get("/static/style.css"),

		"/":                            get("/", "/?q=widget"),
		"/-/status":                    get("/-/status"),
		"/-/storage":                   get("/-/storage", "/-/storage?page=2"),
		"/-/storage/{org}":             get("/-/storage/Acme"),
		"/{repo}/-/storage":            get("/Acme/Widget/-/storage"),
		"/{repo}":                      get("/Acme/Widget", "/Acme/Widget~1"),
		"/{repo}/-/tree/{rev}/{path}":  get("/Acme/Widget/-/tree/main/src", "/Acme/Widget/-/tree/"+e.tip),
		"/{repo}/-/blob/{rev}/{path}":  get("/Acme/Widget/-/blob/main/src/main.go"),
		"/{repo}/-/raw/{rev}/{path}":   get("/Acme/Widget/-/raw/main/src/main.go"),
		"/{repo}/-/commits/{rev}":      get("/Acme/Widget/-/commits/main"),
		"/{repo}/-/commit/{sha}":       get("/Acme/Widget/-/commit/" + e.tip),
		"/{repo}/-/refs":               get("/Acme/Widget/-/refs"),
		"/{repo}/-/history":            get("/Acme/Widget/-/history"),
		"/{repo}/-/snapshot/{unix-ts}": get("/Acme/Widget/-/snapshot/1767225610"),
		"/{repo}/-/issues":             get("/Acme/Widget/-/issues", "/Acme/Widget/-/issues?state=open"),
		"/{repo}/-/issues/{number}":    get("/Acme/Widget/-/issues/1", "/Acme/Widget/-/issues/1?version=1"),
		"/{repo}/-/pulls":              get("/Acme/Widget/-/pulls"),
		"/{repo}/-/pulls/{number}":     get("/Acme/Widget/-/pulls/2"),
		"/{repo}/-/releases":           get("/Acme/Widget/-/releases"),
		"/{repo}/-/releases/{id}":      get("/Acme/Widget/-/releases/5"),
		"/{repo}/-/asset/{id}":         get("/Acme/Widget/-/asset/51"),
		"/{repo}/-/bundle":             get("/Acme/Widget/-/bundle?at=2026-01-01T00:00:10Z"),
		// Not the stylesheet and not a sign-in route, whatever they look like.
		"other": get("/static/", "/static/../Acme/Widget", "/static/style.css/../../Acme/Widget/-/raw/main/README.md",
			"/static/Acme/Widget", "/auth/", "/auth/../Acme/Widget", "/auth/login/../../Acme/Widget/-/raw/main/README.md",
			"/auth/login/", "/auth/credential/x", "/favicon.ico", "/robots.txt", "/Acme/Widget.git/"),

		"/{repo}.git/info/refs": get("/Acme/Widget.git/info/refs?service=git-upload-pack",
			"/Acme/Widget/info/refs?service=git-upload-pack", "/acme/widget~1.git/info/refs?service=git-upload-pack"),
		"/{repo}.git/git-upload-pack": {
			{http.MethodPost, "/Acme/Widget.git/git-upload-pack"}, {http.MethodPost, "/Acme/Widget/git-upload-pack"},
		},
		"/{repo}.git/info/lfs/objects/batch": {{http.MethodPost, "/Acme/Widget.git/info/lfs/objects/batch"}},
		"/{repo}.git/info/lfs/objects/{oid}": get("/Acme/Widget.git/info/lfs/objects/" + strings.Repeat("a", 64)),
		"/{repo}.git/{forbidden}": get("/Acme/Widget.git/HEAD", "/Acme/Widget.git/git-receive-pack",
			"/Acme/Widget.git/info/lfs/locks", "/Acme/Widget.git/info/lfs/objects/"+strings.Repeat("A", 64)),
	}
}

// routesWith returns the examples of every route with the given access:
// first those of routes that serve something to a valid token, then the
// catch-all's.
func routesWith(t *testing.T, e *env, access Access) (served, other []example) {
	t.Helper()
	all := examples(e)
	for _, info := range Routes() {
		if info.Access != access {
			continue
		}
		if len(all[info.Template]) == 0 {
			t.Fatalf("route %q has no example request: add one to examples()", info.Template)
		}
		if info.Template == "other" {
			other = append(other, all[info.Template]...)
		} else {
			served = append(served, all[info.Template]...)
		}
	}
	return served, other
}

// unauthenticated is every route that answers without a session or a
// credential. Adding to this list is a security decision: it must be made
// here, in the spec and in Routes, or this test fails.
var unauthenticated = []string{"/auth/callback", "/auth/login", "/auth/logout", "/static/style.css"}

func TestRouteTable(t *testing.T) {
	e := newLFSEnv(t)
	all := examples(e)
	var public, refused, templates []string
	for _, info := range Routes() {
		templates = append(templates, info.Template)
		switch info.Access {
		case AccessPublic:
			public = append(public, info.Template)
		case AccessRefused:
			refused = append(refused, info.Template)
		}
		if len(all[info.Template]) == 0 {
			t.Errorf("route %q has no example request", info.Template)
		}
		// The table is what the server dispatches by.
		for _, ex := range all[info.Template] {
			r := httptest.NewRequestWithContext(context.Background(), ex.method, ex.target, nil)
			if got := e.srv.classify(r).template; got != info.Template {
				t.Errorf("%s %s is classified as %q, want %q", ex.method, ex.target, got, info.Template)
			}
		}
	}
	sort.Strings(public)
	if !slices.Equal(public, unauthenticated) {
		t.Errorf("routes served without authentication:\n got %v\nwant %v", public, unauthenticated)
	}
	if !slices.Equal(refused, []string{"/{repo}.git/{forbidden}"}) {
		t.Errorf("refused routes = %v", refused)
	}
	// Every page template is in the table, and nothing is there twice.
	for _, template := range web.Templates() {
		if !slices.Contains(templates, template) {
			t.Errorf("page route %q is not in the route table", template)
		}
	}
	sort.Strings(templates)
	if len(slices.Compact(slices.Clone(templates))) != len(templates) || len(all) != len(templates) {
		t.Errorf("route table has %d templates (duplicates?), examples cover %d", len(templates), len(all))
	}
	// A template the table does not know needs a session: closed by default.
	if e.srv.access["/not/in/the/table"] != AccessSession {
		t.Error("an unknown route is not session-only by default")
	}
}
