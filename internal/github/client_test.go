package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	t     *testing.T
	clock *clock.Fake
	gh    *fakegithub.Server
	c     *Client
	logs  *syncBuffer
	spans *tracetest.InMemoryExporter
	trace *obs.Tracing
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	e := &env{t: t, clock: clock.NewFake(t0), logs: &syncBuffer{}, spans: tracetest.NewInMemoryExporter()}
	e.gh = fakegithub.New(t, e.clock)
	e.trace = obs.NewTracing(e.spans, "test")
	t.Cleanup(func() { _ = e.trace.Shutdown(context.Background()) })
	c, err := New(Options{
		AppID: fakegithub.AppID, Key: e.gh.Key(), APIURL: e.gh.URL + "/", GitURL: "https://git.example",
		HTTP:   &http.Client{Timeout: 5 * time.Second},
		Clock:  e.clock,
		Logger: obs.NewLogger(e.logs, slog.LevelDebug), Metrics: obs.NewMetrics(), Tracer: e.trace.Tracer(),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.c = c
	return e
}

// fill adds an installation with n repositories whose IDs start at base.
func (e *env) fill(installation int64, base, n int) {
	e.gh.AddInstallation(installation, fmt.Sprintf("org%d", installation))
	for i := range n {
		e.gh.AddRepo(installation, fakegithub.Repo{ID: int64(base + i), FullName: fmt.Sprintf("org%d/repo-%d", installation, i)})
	}
}

func TestNewValidates(t *testing.T) {
	e := newEnv(t)
	for name, o := range map[string]Options{
		"no app":  {Key: e.gh.Key(), APIURL: "https://a", GitURL: "https://g"},
		"no key":  {AppID: 1, APIURL: "https://a", GitURL: "https://g"},
		"bad api": {AppID: 1, Key: e.gh.Key(), APIURL: "ftp://a", GitURL: "https://g"},
		"bad git": {AppID: 1, Key: e.gh.Key(), APIURL: "https://a", GitURL: ""},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c, err := New(Options{AppID: 1, Key: e.gh.Key(), APIURL: "https://api.example/", GitURL: "https://git.example/"})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.RemoteURL("Acme/App"); got != "https://git.example/Acme/App.git" {
		t.Errorf("RemoteURL = %q", got)
	}
	if !c.PausedUntil().IsZero() {
		t.Error("a new client is paused")
	}
}

func TestListings(t *testing.T) {
	e := newEnv(t)
	for i := range 150 {
		e.gh.AddInstallation(int64(1000+i), fmt.Sprintf("acct%d", i))
	}
	e.gh.Suspend(1003)
	e.fill(1, 1, 250)
	e.fill(2, 5000, 0)
	e.gh.UpdateRepo(7, func(r *fakegithub.Repo) { r.Private, r.Archived, r.Fork = true, true, true })
	ctx := context.Background()

	insts, err := e.c.Installations(ctx)
	if err != nil || len(insts) != 152 {
		t.Fatalf("Installations = %d, %v", len(insts), err)
	}
	if insts[3].ID != 1003 || !insts[3].Suspended() || insts[3].Account != "acct3" || insts[0].Suspended() {
		t.Errorf("installations[0,3] = %+v, %+v", insts[0], insts[3])
	}
	if n := e.gh.Count(fakegithub.Installations); n != 2 {
		t.Errorf("installation pages requested = %d, want 2", n)
	}

	repos, err := e.c.Repositories(ctx, 1)
	if err != nil || len(repos) != 250 {
		t.Fatalf("Repositories = %d, %v", len(repos), err)
	}
	if want := (Repository{ID: 7, FullName: "org1/repo-6", Private: true, Archived: true, Fork: true}); repos[6] != want {
		t.Errorf("repos[6] = %+v", repos[6])
	}
	if n := e.gh.Count(fakegithub.Repositories); n != 3 {
		t.Errorf("repository pages requested = %d, want 3", n)
	}
	// An installation without repositories is a complete, empty listing.
	if repos, err := e.c.Repositories(ctx, 2); err != nil || len(repos) != 0 {
		t.Fatalf("empty installation = %v, %v", repos, err)
	}
	if e.gh.BadJWTs() != 0 {
		t.Errorf("the server refused %d JWTs", e.gh.BadJWTs())
	}
}

// 1,000 repositories cost ten listing pages, the App, one installation page
// and one token.
func TestListingCallBudget(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 1000)
	ctx := context.Background()
	if _, err := e.c.Installations(ctx); err != nil {
		t.Fatal(err)
	}
	repos, err := e.c.Repositories(ctx, 1)
	if err != nil || len(repos) != 1000 {
		t.Fatalf("Repositories = %d, %v", len(repos), err)
	}
	if n := e.gh.Count(""); n != 13 {
		t.Errorf("API calls = %d, want 13: %+v", n, e.gh.Calls())
	}
}

// Whatever goes wrong with a page, the caller gets an error and no data:
// nothing that could be read as "the installation has fewer repositories".
func TestIncompleteListingIsAnError(t *testing.T) {
	limited := map[string]string{"Retry-After": "30"}
	cases := map[string]struct {
		fault      fakegithub.Fault
		incomplete bool
	}{
		"500 on page 1":        {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 1, Status: 500}},
		"502 mid-pagination":   {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 2, Status: 502}},
		"404 mid-pagination":   {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 3, Status: 404}},
		"connection dropped":   {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 2, Drop: true}},
		"timeout":              {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 2, Hang: true}},
		"garbage body":         {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 2, Garbage: true}},
		"rate limited":         {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 2, Status: 429, Header: limited}},
		"total_count too high": {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Times: -1, TotalCountDelta: 1}, incomplete: true},
		"total_count too low":  {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Times: -1, TotalCountDelta: -1}, incomplete: true},
		"total_count changes":  {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 2, TotalCountDelta: -1}, incomplete: true},
		"short page":           {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 1, OmitLast: 1}, incomplete: true},
		"short last page":      {fault: fakegithub.Fault{Endpoint: fakegithub.Repositories, Page: 3, OmitLast: 50}, incomplete: true},
		"token refused":        {fault: fakegithub.Fault{Endpoint: fakegithub.AccessTokens, Status: 500}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if tc.fault.Hang {
				e.c.http.Timeout = 500 * time.Millisecond
			}
			e.fill(1, 1, 250)
			e.gh.Inject(tc.fault)
			repos, err := e.c.Repositories(context.Background(), 1)
			if err == nil || repos != nil {
				t.Fatalf("Repositories = %d repositories, %v; want an error and nil", len(repos), err)
			}
			if errors.Is(err, ErrIncomplete) != tc.incomplete {
				t.Errorf("errors.Is(err, ErrIncomplete) = %v for %v", !tc.incomplete, err)
			}
			// The next attempt, with the fault gone, is complete again.
			e.gh.ClearFaults()
			e.clock.Advance(2 * time.Minute)
			if repos, err := e.c.Repositories(context.Background(), 1); err != nil || len(repos) != 250 {
				t.Fatalf("after the fault: %d, %v", len(repos), err)
			}
		})
	}

	t.Run("installations", func(t *testing.T) {
		e := newEnv(t)
		for i := range 120 {
			e.gh.AddInstallation(int64(1+i), "a")
		}
		e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Installations, Page: 2, Status: 503})
		if insts, err := e.c.Installations(context.Background()); err == nil || insts != nil {
			t.Fatalf("Installations = %d, %v", len(insts), err)
		}
		// The installation listing is checked against GET /app, and a page
		// that looks short does not end it.
		for name, f := range map[string]fakegithub.Fault{
			"count too high":   {Endpoint: fakegithub.App, TotalCountDelta: 1},
			"count too low":    {Endpoint: fakegithub.App, TotalCountDelta: -1},
			"short first page": {Endpoint: fakegithub.Installations, Page: 1, OmitLast: 1},
			"empty first page": {Endpoint: fakegithub.Installations, Page: 1, OmitLast: 100},
			"short last page":  {Endpoint: fakegithub.Installations, Page: 2, OmitLast: 1},
		} {
			e.gh.ResetCalls()
			e.gh.Inject(f)
			insts, err := e.c.Installations(context.Background())
			if !errors.Is(err, ErrIncomplete) || insts != nil {
				t.Errorf("%s: %d installations, %v", name, len(insts), err)
			}
			if n := e.gh.Count(fakegithub.Installations); n != 2 {
				t.Errorf("%s: %d pages requested, want both", name, n)
			}
		}
		if insts, err := e.c.Installations(context.Background()); err != nil || len(insts) != 120 {
			t.Fatalf("without faults: %d, %v", len(insts), err)
		}
		if _, err := decodeInstallations([]byte("[]")); err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{`{}`, `{"installations_count": -1}`, `[]`} {
			e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.App, Garbage: true})
			if _, err := e.c.Installations(context.Background()); err == nil {
				t.Errorf("a garbage /app body (%s) was accepted", body)
			}
		}
		var apiErr *APIError
		_, err := e.c.Repositories(context.Background(), 999)
		if !errors.As(err, &apiErr) || apiErr.Status != 404 || !strings.Contains(err.Error(), "Not Found") {
			t.Errorf("unknown installation: %v", err)
		}
	})
}

func TestDecodeRejects(t *testing.T) {
	for _, body := range []string{
		`{"repositories": []}`,
		`{"total_count": -1, "repositories": []}`,
		`{"total_count": 1, "repositories": [{"id": 0, "full_name": "a/b"}]}`,
		`{"total_count": 1, "repositories": [{"id": 1, "full_name": "a/b/c"}]}`,
		`{"total_count": 1, "repositories": [{"id": 1, "full_name": "../b"}]}`,
		`{"total_count": 1, "repositories": [{"id": 1, "full_name": "a/b c"}]}`,
		`[]`,
	} {
		if _, _, err := decodeRepositories([]byte(body)); err == nil {
			t.Errorf("decodeRepositories(%s) accepted", body)
		}
	}
	for _, body := range []string{`{}`, `[{"id": 0}]`, `[{"id": "x"}]`} {
		if _, err := decodeInstallations([]byte(body)); err == nil {
			t.Errorf("decodeInstallations(%s) accepted", body)
		}
	}
	insts, err := decodeInstallations([]byte(`[{"id": 3, "suspended_at": "0001-01-01T00:00:00Z"}, {"id": 4, "suspended_at": null}]`))
	if err != nil || !insts[0].Suspended() || insts[1].Suspended() {
		t.Errorf("suspended_at decoding = %+v, %v", insts, err)
	}
	const secret = "ghs_secretInTheBody"
	for _, body := range []string{
		`{"token": "` + secret + `", "expires_at": 5}`, `{"token": "` + secret + `"}`,
		`{"expires_at": "2026-01-01T00:00:00Z"}`, `{"token": "` + secret + `\n", "expires_at": "2026-01-01T00:00:00Z"}`,
	} {
		_, _, err := decodeToken([]byte(body))
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("decodeToken(%s) = %v", body, err)
		}
	}
	if errorMessage([]byte(`{"message": "`+strings.Repeat("x ", 300)+`"}`)) == "" || errorMessage([]byte("<html>")) != "" {
		t.Error("errorMessage")
	}
}

func FuzzDecode(f *testing.F) {
	f.Add([]byte(`{"total_count": 1, "repositories": [{"id": 1, "full_name": "a/b", "private": true}]}`))
	f.Add([]byte(`[{"id": 1, "account": {"login": "a"}, "suspended_at": "2026-01-01T00:00:00Z"}]`))
	f.Add([]byte(`{"token": "ghs_x", "expires_at": "2026-01-01T00:00:00Z"}`))
	f.Add([]byte(`{"message": "Bad credentials"}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		if total, repos, err := decodeRepositories(body); err == nil {
			if total < 0 {
				t.Fatalf("negative total_count %d accepted", total)
			}
			for _, r := range repos {
				if r.ID <= 0 || !ValidFullName(r.FullName) || strings.ContainsAny(r.FullName, " \t\n~?#%") {
					t.Fatalf("invalid repository accepted: %+v", r)
				}
			}
		}
		if insts, err := decodeInstallations(body); err == nil {
			for _, i := range insts {
				if i.ID <= 0 {
					t.Fatalf("invalid installation accepted: %+v", i)
				}
			}
		}
		if tok, exp, err := decodeToken(body); err == nil && (tok == "" || exp.IsZero()) {
			t.Fatal("empty token accepted")
		} else if err != nil && tok != "" {
			t.Fatal("a token came back with an error")
		}
		_ = errorMessage(body)
	})
}
