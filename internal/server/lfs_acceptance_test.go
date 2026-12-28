package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/githttp"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// newLFSEnv is newEnv with LFS on.
func newLFSEnv(t *testing.T) *env {
	t.Helper()
	dir := lfs.NewDir(filepath.Join(t.TempDir(), "lfs"))
	if err := dir.Prepare(); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, func(o *Options) { o.LFS = lfs.NewReader(o.State, dir) })
	e.lfs = dir
	return e
}

type anyRoom struct{}

func (anyRoom) Room(uint64) bool { return true }

// syncLFS mirrors a repository and its LFS objects.
func (e *env) syncLFS(id int64, u *fakeupstream.Repo) {
	e.t.Helper()
	e.Sync(id, u)
	m, err := lfs.New(lfs.Options{State: e.State, Mirrors: e.Mirror, Storage: e.lfs, Guard: anyRoom{}, Clock: e.Clock, Metrics: e.Metrics})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := m.Sync(context.Background(), id, lfs.Remote{
		URL: u.URL(), Credentials: func(context.Context, *gitx.Credentials) (*gitx.Credentials, error) {
			return &gitx.Credentials{Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword}, nil
		},
	}); err != nil {
		e.t.Fatal(err)
	}
}

// batch sends a batch request the way git-lfs does.
func (e *env) batch(repo, operation, cred string, oids ...string) (page, lfs.BatchResponse) {
	e.t.Helper()
	in := lfs.BatchRequest{Operation: operation, Transfers: []string{"basic", "ssh"}}
	for _, oid := range oids {
		in.Objects = append(in.Objects, lfs.BatchObject{OID: oid, Size: 1})
	}
	body, err := json.Marshal(in)
	if err != nil {
		e.t.Fatal(err)
	}
	p := e.postLFS(repo, string(body), cred)
	var out lfs.BatchResponse
	if p.Status == http.StatusOK {
		if err := json.Unmarshal([]byte(p.Body), &out); err != nil {
			e.t.Fatalf("%v: %s", err, p.Body)
		}
	}
	return p, out
}

func (e *env) postLFS(repo, body, cred string) page {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, e.http.URL+"/"+repo+".git/info/lfs/objects/batch", strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", lfs.MediaType)
	for k, v := range basic(cred) {
		req.Header.Set(k, v)
	}
	return (&browser{t: e.t, base: e.http.URL, client: http.DefaultClient}).do(req)
}

// A repository's endpoint hands out the objects that repository references
// and no others, to whoever may clone it, and takes none.
func TestAcceptance_LFSScoped(t *testing.T) {
	e := newLFSEnv(t)
	private := e.Add(2, "acme/private")
	mine := e.up.CommitLFS("main", "model", []byte("a model of a widget"))
	lost := e.up.CommitLFS("main", "lost", []byte("lost"))
	e.up.DropLFS(lost)
	theirs := private.CommitLFS("main", "secret", []byte(secret+" model"))
	e.syncLFS(1, e.up)
	e.syncLFS(2, private)
	user := e.signIn()
	cred := user.mint()
	if p := user.get("/Acme/Widget"); !strings.Contains(p.Body, "Git LFS objects stored: 1") {
		t.Errorf("the summary does not say what is stored:\n%s", p.Body)
	}
	unknown := strings.Repeat("0", 64)

	p, out := e.batch("Acme/Widget", "download", cred, mine, theirs, lost, unknown, "../../etc/passwd")
	if p.Status != http.StatusOK || p.Header.Get("Content-Type") != lfs.MediaType || out.Transfer != "basic" || len(out.Objects) != 5 {
		t.Fatalf("batch: %d %v %s", p.Status, p.Header, p.Body)
	}
	href := e.http.URL + "/Acme/Widget.git/info/lfs/objects/" + mine
	if got := out.Objects[0]; got.Error != nil || got.Size != 19 || got.Actions["download"].Href != href {
		t.Fatalf("the repository's object: %+v", got)
	}
	for _, got := range out.Objects[1:] {
		if got.Error == nil || got.Error.Code != http.StatusNotFound || len(got.Actions) != 0 {
			t.Errorf("object %.8s: %+v", got.OID, got)
		}
	}
	// One of another repository looks like one that is nowhere.
	if out.Objects[1].Error.Message != out.Objects[3].Error.Message {
		t.Error("the answer tells that another repository has the object")
	}
	if strings.Contains(p.Body, cred) {
		t.Error("the answer repeats the credential")
	}

	get := func(repo, oid string, header map[string]string) page {
		return e.raw(http.MethodGet, "/"+repo+".git/info/lfs/objects/"+oid, header)
	}
	if p := get("Acme/Widget", mine, basic(cred)); p.Status != http.StatusOK || p.Body != "a model of a widget" {
		t.Errorf("download: %d %q", p.Status, p.Body)
	}
	resume := basic(cred)
	resume["Range"] = "bytes=8-"
	if p := get("Acme/Widget", mine, resume); p.Status != http.StatusPartialContent || p.Body != "of a widget" {
		t.Errorf("resumed download: %d %q", p.Status, p.Body)
	}
	for name, p := range map[string]page{
		"another repository's object": get("Acme/Widget", theirs, basic(cred)),
		"an object not mirrored":      get("Acme/Widget", lost, basic(cred)),
		"an unknown object":           get("Acme/Widget", unknown, basic(cred)),
		"an unknown repository":       get("acme/nothing", mine, basic(cred)),
	} {
		if p.Status != http.StatusNotFound || p.Header.Get("Content-Type") != lfs.MediaType {
			t.Errorf("%s: %d %q", name, p.Status, p.Body)
		}
	}
	for name, header := range map[string]map[string]string{"nobody": nil, "a wrong credential": basic("ghm_guess.guess")} {
		if p := get("acme/private", theirs, header); p.Status != http.StatusUnauthorized || strings.Contains(p.Body, secret) {
			t.Errorf("download by %s: %d", name, p.Status)
		}
	}

	// Nothing can be put there, whoever asks.
	if p, _ := e.batch("Acme/Widget", "upload", cred, unknown); p.Status != http.StatusForbidden || !strings.Contains(p.Body, "read-only") {
		t.Errorf("upload: %d %s", p.Status, p.Body)
	}
	for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete} {
		if p := e.raw(method, "/Acme/Widget.git/info/lfs/objects/"+mine, basic(cred)); p.Status != http.StatusMethodNotAllowed {
			t.Errorf("%s of an object: %d", method, p.Status)
		}
	}
	if p := e.raw(http.MethodPost, "/Acme/Widget.git/info/lfs/locks", basic(cred)); p.Status != http.StatusForbidden || p.Body != githttp.ForbiddenBody {
		t.Errorf("locking: %d %q", p.Status, p.Body)
	}
	if n := testutil.ToFloat64(e.Metrics.LFSRequests.WithLabelValues("download", "ok")); n != 2 {
		t.Errorf("%v downloads counted", n)
	}
	if strings.Contains(e.logs.String(), cred) {
		t.Error("the credential is in the log")
	}
}

func TestLFSBatchRefusals(t *testing.T) {
	e := newLFSEnv(t)
	cred := e.signIn().mint()
	objects := strings.TrimSuffix(strings.Repeat(fmt.Sprintf(`{"oid":"%s","size":1},`, strings.Repeat("0", 64)), 1001), ",")
	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"not JSON":         {"hello", http.StatusUnprocessableEntity},
		"no operation":     {`{}`, http.StatusForbidden},
		"another hash":     {`{"operation":"download","hash_algo":"sha512"}`, http.StatusConflict},
		"too many objects": {`{"operation":"download","objects":[` + objects + `]}`, http.StatusRequestEntityTooLarge},
		"too long":         {`{"operation":"` + strings.Repeat("x", 1<<20) + `"}`, http.StatusRequestEntityTooLarge},
	} {
		if p := e.postLFS("Acme/Widget", tc.body, cred); p.Status != tc.status || p.Header.Get("Content-Type") != lfs.MediaType {
			t.Errorf("%s: %d %q, want %d", name, p.Status, p.Body, tc.status)
		}
	}
	e.Add(3, "acme/new")
	if p, _ := e.batch("acme/new", "download", cred); p.Status != http.StatusServiceUnavailable || p.Header.Get("Retry-After") == "" {
		t.Errorf("a repository not synced yet: %d", p.Status)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, e.http.URL+"/Acme/Widget.git/info/lfs/objects/batch", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", basic(cred)["Authorization"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	if _ = resp.Body.Close(); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET of the batch endpoint: %d", resp.StatusCode)
	}
}

// With LFS off, which is the default, its endpoints are refused like any
// other service that is not upload-pack.
func TestAcceptance_LFSOptIn(t *testing.T) {
	e := newEnv(t)
	cred := e.signIn().mint()
	for _, header := range []map[string]string{nil, basic(cred)} {
		for method, target := range map[string]string{
			http.MethodPost: "/Acme/Widget.git/info/lfs/objects/batch",
			http.MethodGet:  "/Acme/Widget.git/info/lfs/objects/" + strings.Repeat("a", 64),
		} {
			if p := e.raw(method, target, header); p.Status != http.StatusForbidden || p.Body != githttp.ForbiddenBody {
				t.Errorf("%s %s: %d %q", method, target, p.Status, p.Body)
			}
		}
	}
}
