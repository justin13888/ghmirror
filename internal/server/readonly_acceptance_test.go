package server

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/githttp"
)

// notUploadPack are requests for any git service but upload-pack, and for
// the files the dumb protocol reads.
var notUploadPack = []string{
	"/Acme/Widget.git/info/refs?service=git-receive-pack",
	"/Acme/Widget.git/git-receive-pack",
	"/Acme/Widget/info/refs?service=git-receive-pack",
	"/Acme/Widget/git-receive-pack",
	"/Acme/Widget.git/info/refs?service=git-upload-archive",
	"/Acme/Widget.git/git-upload-archive",
	"/Acme/Widget/git-upload-archive",
	"/Acme/Widget.git/info/refs?service=git-lfs-transfer",
	"/Acme/Widget.git/info/refs",
	"/Acme/Widget/info/refs",
	"/Acme/Widget.git/HEAD",
	"/Acme/Widget.git/config",
	"/Acme/Widget.git/packed-refs",
	"/Acme/Widget.git/refs/heads/main",
	"/Acme/Widget.git/objects/info/packs",
	"/Acme/Widget.git/objects/info/alternates",
	"/Acme/Widget.git/objects/00/11223344556677889900aabbccddeeff001122",
	"/Acme/Widget.git/objects/pack/pack-00.pack",
	"/Acme/Widget.git/info/lfs/objects/batch",
}

// A push and every service that is not upload-pack are refused, and the
// source has no code path that could serve one.
func TestAcceptance_ReadOnly(t *testing.T) {
	e := newEnv(t)
	b := e.signIn()
	cred := b.mint()
	session := map[string]string{"Cookie": "ghm_session=" + b.cookie("ghm_session")}
	before, err := e.Repo(1).Live(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("git push", func(t *testing.T) {
		for _, version := range []string{"0", "2"} {
			for _, repo := range []string{"Acme/Widget.git", "Acme/Widget"} {
				url := e.cloneURL(repo, cred)
				clone := filepath.Join(t.TempDir(), "clone.git")
				e.mustGit("", version, "clone", "--quiet", "--bare", url, clone)
				for _, refspec := range []string{
					"refs/heads/main:refs/heads/pushed", // a new branch
					"+refs/tags/v1:refs/heads/main",     // overwrite
					":refs/heads/main",                  // delete
				} {
					_, err := e.git(clone, version, "push", "--quiet", url, refspec)
					if err == nil {
						t.Fatalf("protocol %s: push %s to %s succeeded", version, refspec, repo)
					}
					if !strings.Contains(err.Error(), "403") {
						t.Errorf("protocol %s: push %s failed without the refusal: %v", version, refspec, err)
					}
				}
			}
		}
	})

	t.Run("other services", func(t *testing.T) {
		refused, _ := routesWith(t, e, AccessRefused)
		all := append(targets(refused), notUploadPack...)
		for _, target := range all {
			r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
			if got := e.srv.classify(r); e.srv.access[got.template] != AccessRefused {
				t.Errorf("%s is routed to %q, which is not the refusal", target, got.template)
			}
		}
		for _, target := range all {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				for who, header := range map[string]map[string]string{"anonymous": nil, "credential": basic(cred), "session": session} {
					p := e.raw(method, target, header)
					if p.Status != http.StatusForbidden || p.Body != githttp.ForbiddenBody {
						t.Errorf("%s %s (%s): %d %q", method, target, who, p.Status, p.Body)
					}
				}
			}
		}
		// The HTML side changes nothing either: every method but GET and
		// HEAD is refused, signed in or not.
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			for _, target := range []string{"/Acme/Widget", "/Acme/Widget/-/tree/main", "/Acme/Widget/-/refs", "/"} {
				if p := e.raw(method, target, session); p.Status != http.StatusMethodNotAllowed {
					t.Errorf("%s %s: status %d", method, target, p.Status)
				}
			}
		}
	})

	after, err := e.Repo(1).Live(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !after.Equal(before) {
		t.Errorf("the mirror's refs changed:\nbefore %v\nafter  %v", before, after)
	}

	// No non-test source names the service that accepts pushes: the
	// refusal works by serving upload-pack only, not by naming what it
	// rejects, so there is no handler to reach by accident.
	t.Run("source scan", func(t *testing.T) {
		root, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		forbidden := "receive" + "-pack"
		scanned := 0
		for _, dir := range []string{"cmd", "internal"} {
			err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					if d.Name() == "testdata" {
						return filepath.SkipDir
					}
					return nil
				}
				if strings.HasSuffix(path, "_test.go") {
					return nil
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				scanned++
				if strings.Contains(string(data), forbidden) {
					t.Errorf("%s mentions %s", path, forbidden)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if scanned < 40 {
			t.Fatalf("scanned only %d source files under %s; is the tree where the test expects it?", scanned, root)
		}
	})
}
