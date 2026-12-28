//go:build e2e && unix

package e2e

import (
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/test/e2e/relay"
)

// Issues, pull requests and releases through the real binary: from the
// settings to the signed-in reader's pages and download.
func TestAcceptance_ArchiveMirrored(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	up := fakeupstream.New(t)
	gh.ProtectUpstream(up)
	gh.AddInstallation(1, "acme")
	up.Create("acme/app").Commit("main", "one")
	gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	long := time.Now().Add(-48 * time.Hour)
	gh.SetThread(10, fakegithub.Thread{Number: 1, Title: "It breaks", UpdatedAt: long})
	gh.SetThread(10, fakegithub.Thread{
		Number: 2, Pull: true, Title: "Fix it", UpdatedAt: long,
		Reviews: []fakegithub.Said{{ID: 1, Author: "ada", State: "APPROVED", At: long}},
	})
	gh.SetRelease(10, fakegithub.Release{ID: 5, Tag: "v1", PublishedAt: long, Assets: []fakegithub.Asset{{ID: 51, Name: "app.zip", Content: []byte("zipped")}}})
	idp := fakeoidc.New(t)
	door := relay.New(t)
	base := "http://" + door.Addr()
	p := serve(t, t.TempDir(),
		"GHM_APP_KEY_FILE="+gh.KeyFile(true), "GHM_GITHUB_API_URL="+gh.URL, "GHM_GITHUB_URL="+up.URL,
		"GHM_PUBLIC_URL="+base, "GHM_POLL_INTERVAL=1s",
		"GHM_ARCHIVE_ISSUES=true", "GHM_ARCHIVE_PULLS=true", "GHM_ARCHIVE_RELEASES=true",
		"GHM_OIDC_ISSUER="+idp.URL, "GHM_OIDC_CLIENT_ID="+idp.ClientID, "GHM_OIDC_CLIENT_SECRET_FILE="+idp.ClientSecretFile(t))
	door.To(p.public)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Timeout: deadline}
	p.logs.waitFor(t, "synced")
	// Releases are read last.
	stop := time.Now().Add(deadline)
	for !strings.Contains(getPage(t, browser, "http://"+p.addr+"/metrics").body, `ghmirror_archive_syncs_total{kind="release",outcome="ok"} 1`) {
		if time.Now().After(stop) {
			t.Fatalf("nothing is archived within %v:\n%s", deadline, p.logs.String())
		}
		time.Sleep(50 * time.Millisecond) // polling another process
	}
	for path, want := range map[string]string{
		"issues": "It breaks", "issues/1": "It breaks", "pulls/2": "approved these changes", "releases/5": "app.zip", "asset/51": "zipped",
	} {
		if got := getPage(t, browser, base+"/acme/app/-/"+path); !strings.Contains(got.body, want) {
			t.Errorf("%s lacks %q:\n%s", path, want, got.body)
		}
	}
	for _, secret := range append(gh.Tokens(), fakegithub.AssetSignature) {
		if strings.Contains(p.logs.String(), secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
}
