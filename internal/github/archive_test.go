package github

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

var ref = RepoRef{Installation: 1, FullName: "org1/repo-0"}

// archiveEnv has the repository of ref, with ID 10.
func archiveEnv(t *testing.T) *env {
	e := newEnv(t)
	e.fill(1, 10, 1)
	return e
}

// listed collects the numbers of a listing.
func (e *env) listed(pulls bool) (numbers []int64, pages int, err error) {
	err = e.c.Threads(context.Background(), ref, pulls, func(refs []ThreadRef) (bool, error) {
		pages++
		for _, r := range refs {
			if r.Pull == pulls {
				numbers = append(numbers, r.Number)
			}
		}
		return true, nil
	})
	return numbers, pages, err
}

func TestThreads(t *testing.T) {
	e := archiveEnv(t)
	for n := range int64(250) {
		e.gh.SetThread(10, fakegithub.Thread{Number: n + 1, Pull: n%50 == 0, UpdatedAt: t0.Add(time.Duration(n) * time.Minute)})
	}
	issues, pages, err := e.listed(false)
	if err != nil || len(issues) != 245 || issues[0] != 250 || pages != 3 {
		t.Errorf("issues: %d on %d pages, %v", len(issues), pages, err)
	}
	pulls, _, err := e.listed(true)
	if err != nil || !slices.Equal(pulls, []int64{201, 151, 101, 51, 1}) {
		t.Errorf("pull requests: %v, %v", pulls, err)
	}
	// The caller has seen enough.
	e.gh.ResetCalls()
	err = e.c.Threads(context.Background(), ref, false, func([]ThreadRef) (bool, error) { return false, nil })
	if n := e.gh.Count(fakegithub.Issues); err != nil || n != 1 {
		t.Errorf("%d pages were read, %v", n, err)
	}
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Issues, Garbage: true})
	if _, _, err := e.listed(false); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("garbage: %v", err)
	}
	if err := e.c.Threads(context.Background(), RepoRef{1, "../x"}, false, nil); err == nil {
		t.Error("a name that is none was asked for")
	}
}

func TestThreadAndComments(t *testing.T) {
	e := archiveEnv(t)
	said := []fakegithub.Said{{ID: 1, Author: "ada", Body: "x", At: t0}, {ID: 2, Body: "y", At: t0.Add(time.Minute)}}
	e.gh.SetThread(10, fakegithub.Thread{Number: 1, Title: "T", UpdatedAt: t0, Comments: said})
	e.gh.SetThread(10, fakegithub.Thread{Number: 2, Pull: true, UpdatedAt: t0, Comments: said[:1], Reviews: said, ReviewComments: said[1:]})
	ctx := context.Background()
	issue, err := e.c.Thread(ctx, ref, false, 1)
	if err != nil || issue.Title != "T" || len(issue.Comments) != 2 || issue.Comments[1].User != nil {
		t.Errorf("issue: %+v, %v", issue, err)
	}
	pull, err := e.c.Thread(ctx, ref, true, 2)
	if err != nil || len(pull.Comments) != 1 || len(pull.Reviews) != 2 || len(pull.ReviewComments) != 1 {
		t.Errorf("pull request: %+v, %v", pull, err)
	}
	for _, status := range []int{http.StatusNotFound, http.StatusGone, http.StatusMovedPermanently} {
		e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Issue, Status: status, Header: map[string]string{"Location": e.gh.URL + "/repositories/99/issues/1"}})
		if _, err := e.c.Thread(ctx, ref, false, 1); !errors.Is(err, ErrGone) {
			t.Errorf("HTTP %d: %v", status, err)
		}
	}
	var refs []CommentRef
	for _, onDiffs := range []bool{false, true} {
		if err := e.c.CommentRefs(ctx, ref, onDiffs, func(page []CommentRef) (bool, error) {
			refs = append(refs, page...)
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	later := t0.Add(time.Minute)
	if want := []CommentRef{{1, later, false}, {1, t0, false}, {2, t0, true}, {2, later, true}}; !slices.EqualFunc(refs, want, func(a, b CommentRef) bool {
		return a.Thread == b.Thread && a.Pull == b.Pull && a.UpdatedAt.Equal(b.UpdatedAt)
	}) {
		t.Errorf("comments = %v, want %v", refs, want)
	}
}

// The names of the owner and the repository say nothing about a comment.
func TestCommentsOfARepositoryNamedPull(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "pull")
	e.gh.AddRepo(1, fakegithub.Repo{ID: 1, FullName: "pull/pull"})
	for n, pull := range []bool{false, true} {
		e.gh.SetThread(1, fakegithub.Thread{Number: int64(n + 1), Pull: pull, UpdatedAt: t0, Comments: []fakegithub.Said{{ID: int64(n + 1), At: t0}}})
	}
	got := map[int64]bool{}
	err := e.c.CommentRefs(context.Background(), RepoRef{1, "pull/pull"}, false, func(page []CommentRef) (bool, error) {
		for _, c := range page {
			got[c.Thread] = c.Pull
		}
		return true, nil
	})
	if err != nil || len(got) != 2 || got[1] || !got[2] {
		t.Errorf("on pull requests: %v, %v", got, err)
	}
}

func TestFeatures(t *testing.T) {
	e := archiveEnv(t)
	ctx := context.Background()
	if got, err := e.c.Features(ctx, ref); err != nil || got != (Features{ID: 10, Issues: true, Pulls: true}) {
		t.Errorf("features = %+v, %v", got, err)
	}
	e.gh.DisableIssues(10)
	e.gh.DisablePulls(10)
	if got, err := e.c.Features(ctx, ref); err != nil || got != (Features{ID: 10}) {
		t.Errorf("turned off: %+v, %v", got, err)
	}
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.OneRepo, Status: 200}) // a body without the fields
	if got, err := e.c.Features(ctx, ref); err == nil {
		t.Errorf("without an ID: %+v", got)
	}
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.OneRepo, Garbage: true})
	if got, err := e.c.Features(ctx, ref); err == nil {
		t.Errorf("garbage: %+v", got)
	}
	e.gh.UpdateRepo(10, func(r *fakegithub.Repo) { r.FullName = "org1/new" })
	if got, err := e.c.Features(ctx, ref); !isStatus(err, http.StatusMovedPermanently) {
		t.Errorf("renamed: %+v, %v", got, err)
	}
}

func TestReleasesAndAssets(t *testing.T) {
	e := archiveEnv(t)
	content := bytes.Repeat([]byte("0123456789"), 100_000)
	e.gh.SetRelease(10, fakegithub.Release{ID: 5, Tag: "v1", PublishedAt: t0, Assets: []fakegithub.Asset{{ID: 51, Name: "a.zip", Content: content}}})
	ctx := context.Background()
	list, err := e.c.Releases(ctx, ref)
	if err != nil || len(list) != 1 || list[0].TagName != "v1" || list[0].Assets[0].Size != int64(len(content)) {
		t.Fatalf("releases: %+v, %v", list, err)
	}
	for id, want := range map[int64]bool{5: true, 6: false} {
		if got, err := e.c.HasRelease(ctx, ref, id); got != want || err != nil {
			t.Errorf("release %d: %v, %v", id, got, err)
		}
	}
	read := func() ([]byte, error) {
		body, err := e.c.Asset(ctx, ref, 51)
		if err != nil {
			return nil, err
		}
		defer func() { _ = body.Close() }()
		return io.ReadAll(body)
	}
	// The storage host refuses a request that brings the token.
	if got, err := read(); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("%d bytes, %v", len(got), err)
	}
	e.gh.RevokeTokens()
	if _, err := read(); err != nil {
		t.Errorf("with a revoked token: %v", err)
	}
	if _, err := e.c.Asset(ctx, ref, 52); !errors.Is(err, ErrGone) {
		t.Errorf("an asset that is gone: %v", err)
	}
	var api *APIError
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AssetContent, Status: 403})
	if _, err := read(); !errors.As(err, &api) || api.Status != 403 {
		t.Errorf("refused: %v", err)
	}
	for _, to := range []string{"ftp://storage.example/x", "", "http://127.0.0.1:1/signed?signature=" + fakegithub.AssetSignature} {
		e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AssetContent, Status: 302, Header: map[string]string{"Location": to}})
		if _, err := read(); err == nil || strings.Contains(err.Error(), fakegithub.AssetSignature) {
			t.Errorf("redirect to %q: %v", to, err)
		}
	}
	var limited *RateLimitError
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AssetContent, Status: 429, Header: map[string]string{"Retry-After": "60"}})
	if _, err := read(); !errors.As(err, &limited) {
		t.Errorf("limited: %v", err)
	}
	if _, err := read(); !errors.As(err, &limited) {
		t.Errorf("while limited: %v", err)
	}
	for _, secret := range append(e.gh.Tokens(), fakegithub.AssetSignature) {
		if strings.Contains(e.logs.String(), secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
}

// An endless chain of redirects ends, and none after the first gets the token.
func TestAssetRedirectLoop(t *testing.T) {
	e := archiveEnv(t)
	hops := 0
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hops++; r.Header.Get("Authorization") != "" {
			t.Error("the token went to another host")
		}
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer loop.Close()
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AssetContent, Status: 302, Header: map[string]string{"Location": loop.URL}})
	if _, err := e.c.Asset(context.Background(), ref, 51); err == nil || hops != maxAssetRedirects {
		t.Errorf("%d hops, %v", hops, err)
	}
}

// What the storage host refuses is the asset's own error: it pauses nothing
// and does not cost the token.
func TestStorageHostRefuses(t *testing.T) {
	e := archiveEnv(t)
	status := 0
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.WriteHeader(status)
	}))
	defer storage.Close()
	for _, status = range []int{401, 403, 404, 429, 503} {
		e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AssetContent, Status: 302, Header: map[string]string{"Location": storage.URL}})
		_, err := e.c.Asset(context.Background(), ref, 51)
		var limited *RateLimitError
		if err == nil || errors.As(err, &limited) || errors.Is(err, ErrGone) || !strings.Contains(err.Error(), "storage host") {
			t.Errorf("HTTP %d: %v", status, err)
		}
		if until := e.c.PausedUntil(); !until.IsZero() {
			t.Fatalf("HTTP %d: everything pauses until %v", status, until)
		}
	}
	if _, err := e.c.Releases(context.Background(), ref); err != nil {
		t.Errorf("the API afterwards: %v", err)
	}
	if n := len(e.gh.Tokens()); n != 1 {
		t.Errorf("%d tokens were issued", n)
	}
}

// A rate limit without a hint backs off from the start again once GitHub has
// answered a download, whatever the storage host then says.
func TestAssetSuccessResetsTheBackoff(t *testing.T) {
	refusing := httptest.NewServer(http.NotFoundHandler())
	defer refusing.Close()
	for name, tc := range map[string]struct {
		answer *fakegithub.Fault // nil: the fake sends the client on to the content
		fails  bool
		second time.Duration
	}{
		"redirect":             {second: time.Minute},
		"direct":               {answer: &fakegithub.Fault{Status: 200}, second: time.Minute},
		"storage host refuses": {answer: &fakegithub.Fault{Status: 302, Header: map[string]string{"Location": refusing.URL}}, fails: true, second: time.Minute},
		"refused redirect":     {answer: &fakegithub.Fault{Status: 302, Header: map[string]string{"Location": "ftp://storage.example/x"}}, fails: true, second: time.Minute},
		"API error":            {answer: &fakegithub.Fault{Status: 500}, fails: true, second: 2 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			e := archiveEnv(t)
			e.gh.SetRelease(10, fakegithub.Release{ID: 5, Tag: "v1", PublishedAt: t0, Assets: []fakegithub.Asset{{ID: 51, Name: "a", Content: []byte("a")}}})
			ctx := context.Background()
			limited := func(want time.Duration) {
				t.Helper()
				e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AssetContent, Status: 429})
				now := e.clock.Now()
				var rl *RateLimitError
				if _, err := e.c.Asset(ctx, ref, 51); !errors.As(err, &rl) || rl.Until.Sub(now) != want {
					t.Fatalf("limited: %v, want a pause of %v", err, want)
				}
				e.clock.Set(rl.Until)
			}
			limited(time.Minute)
			if tc.answer != nil {
				tc.answer.Endpoint = fakegithub.AssetContent
				e.gh.Inject(*tc.answer)
			}
			body, err := e.c.Asset(ctx, ref, 51)
			if (err != nil) != tc.fails {
				t.Fatalf("the download in between: %v", err)
			}
			if err == nil {
				_ = body.Close()
			}
			limited(tc.second)
		})
	}
}

// A run of downloads notices by itself that little of the quota is left.
func TestAssetsNoteTheQuota(t *testing.T) {
	e := archiveEnv(t)
	e.gh.SetRelease(10, fakegithub.Release{ID: 5, Tag: "v1", PublishedAt: t0, Assets: []fakegithub.Asset{{ID: 51, Name: "a", Content: []byte("a")}}})
	ctx := context.Background()
	if _, err := e.c.Releases(ctx, ref); err != nil {
		t.Fatal(err)
	}
	e.gh.SetQuota(10, 5000, t0.Add(time.Hour))
	body, err := e.c.Asset(ctx, ref, 51)
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	var limited *RateLimitError
	if _, err := e.c.Asset(ctx, ref, 51); !errors.As(err, &limited) || !limited.Until.Equal(t0.Add(time.Hour)) {
		t.Errorf("the next one: %v", err)
	}
	if n := e.gh.Count(fakegithub.AssetContent); n != 1 {
		t.Errorf("%d assets were asked for", n)
	}
}

// What can wait waits while little of an installation's quota is left; its
// listing of repositories does not.
func TestQuotaReserve(t *testing.T) {
	e := archiveEnv(t)
	ctx := context.Background()
	e.gh.SetQuota(999, 5000, t0.Add(time.Hour))
	if _, err := e.c.Repositories(ctx, 1); err != nil {
		t.Fatal(err)
	}
	var limited *RateLimitError
	if _, err := e.c.Releases(ctx, ref); !errors.As(err, &limited) || !limited.Until.Equal(t0.Add(time.Hour)) {
		t.Errorf("releases: %v", err)
	}
	if _, err := e.c.Asset(ctx, ref, 1); !errors.As(err, &limited) {
		t.Errorf("asset: %v", err)
	}
	if n := e.gh.Count(fakegithub.Releases); n != 0 {
		t.Errorf("%d requests although it was to wait", n)
	}
	if _, err := e.c.Repositories(ctx, 1); err != nil {
		t.Errorf("discovery: %v", err)
	}
	e.clock.Advance(time.Hour)
	if _, err := e.c.Releases(ctx, ref); err != nil {
		t.Errorf("after the reset: %v", err)
	}
}
