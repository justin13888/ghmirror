//go:build unix

package cli

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

// checkEnviron is serveEnviron with a GitHub and an identity provider that
// answer: a fake API without installations, the App key it accepts, and a
// fake OIDC issuer.
func checkEnviron(t *testing.T, dataDir string, extra ...string) []string {
	t.Helper()
	gh := fakegithub.New(t, clock.System{})
	return githubEnviron(gh, dataDir, append([]string{"GHM_OIDC_ISSUER=" + fakeoidc.New(t).URL}, extra...)...)
}

func githubEnviron(gh *fakegithub.Server, dataDir string, extra ...string) []string {
	return serveEnviron(dataDir, append([]string{
		"GHM_APP_ID=" + strconv.Itoa(fakegithub.AppID),
		"GHM_APP_KEY_FILE=" + gh.KeyFile(false),
		"GHM_GITHUB_API_URL=" + gh.URL,
	}, extra...)...)
}

// The App check authenticates, lists everything the App can read and says
// what serve would do with each repository, and why.
func TestCheckAppListsWhatWouldBeMirrored(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	gh.AddInstallation(1, "acme")
	gh.AddInstallation(2, "other")
	gh.AddInstallation(3, "asleep")
	gh.Suspend(3)
	gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	gh.AddRepo(1, fakegithub.Repo{ID: 11, FullName: "Acme/Secret-Plans"})
	gh.AddRepo(1, fakegithub.Repo{ID: 12, FullName: "acme/old", Archived: true})
	gh.AddRepo(1, fakegithub.Repo{ID: 13, FullName: "acme/forked", Fork: true})
	gh.AddRepo(2, fakegithub.Repo{ID: 20, FullName: "other/tool"})
	gh.AddRepo(3, fakegithub.Repo{ID: 30, FullName: "asleep/hidden"})
	environ := githubEnviron(gh, t.TempDir(), "GHM_OIDC_ISSUER="+fakeoidc.New(t).URL, "GHM_INCLUDE=acme/*", "GHM_EXCLUDE=acme/secret-*",
		"GHM_SKIP_ARCHIVED=true", "GHM_SKIP_FORKS=true")

	code, out, errOut := runMain(t, environ, "check")
	if code != ExitOK {
		t.Fatalf("check: exit %d, stderr %q\n%s", code, errOut, out)
	}
	status, detail := reportLine(t, out, CheckApp)
	if want := "app 4242 authenticated; 3 installation(s), 1 suspended; 1 repositories would be mirrored, 4 skipped"; status != "ok" || detail != want {
		t.Errorf("%s: %s %q, want %q", CheckApp, status, detail, want)
	}
	for _, line := range []string{
		"      mirror acme/app\n",
		"      skip Acme/Secret-Plans (excluded by acme/secret-*)\n",
		"      skip acme/old (archived, and skip_archived is set)\n",
		"      skip acme/forked (a fork, and skip_forks is set)\n",
		"      skip other/tool (matches no include glob)\n",
		"      suspended installation 3 (asleep): its repositories cannot be listed or fetched\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("the report lacks %q:\n%s", line, out)
		}
	}
	if strings.Contains(out, "asleep/hidden") {
		t.Errorf("a repository of a suspended installation was listed:\n%s", out)
	}
	for _, tok := range gh.Tokens() {
		if strings.Contains(out+errOut, tok) {
			t.Fatal("the report contains an installation token")
		}
	}

	// Failures: GitHub refuses the App, the key is missing, a listing is
	// incomplete. Each fails the check; none prints a partial list.
	for name, tc := range map[string]struct {
		extra []string
		fault *fakegithub.Fault
		want  string
	}{
		"wrong app":         {extra: []string{"GHM_APP_ID=7"}, want: "HTTP 401"},
		"missing key":       {extra: []string{"GHM_APP_KEY_FILE=/nonexistent/app.pem"}, want: "read App key"},
		"incomplete":        {fault: &fakegithub.Fault{Endpoint: fakegithub.Repositories, TotalCountDelta: 1}, want: "listing is incomplete"},
		"listing refused":   {fault: &fakegithub.Fault{Endpoint: fakegithub.Repositories, Status: 403, Installation: 2}, want: "installation 2 (other)"},
		"count mismatch":    {fault: &fakegithub.Fault{Endpoint: fakegithub.App, TotalCountDelta: -1}, want: "listing is incomplete"},
		"token unavailable": {fault: &fakegithub.Fault{Endpoint: fakegithub.AccessTokens, Status: 500}, want: "HTTP 500"},
	} {
		t.Run(name, func(t *testing.T) {
			gh.ClearFaults()
			if tc.fault != nil {
				gh.Inject(*tc.fault)
			}
			code, out, errOut := runMain(t, append(environ, tc.extra...), "check")
			status, detail := reportLine(t, out, CheckApp)
			if code != ExitFailure || status != "FAIL" || !strings.Contains(detail, tc.want) || !strings.Contains(errOut, "1 check(s) failed") {
				t.Fatalf("exit %d, %s %q, stderr %q", code, status, detail, errOut)
			}
			if strings.Contains(out, "mirror acme/app") || strings.Contains(out, "suspended installation") {
				t.Errorf("a failed check listed repositories:\n%s", out)
			}
		})
	}
}

// A kind of the archive that is on and may not be read fails the check, and
// names what to grant where.
func TestAcceptance_ArchiveOptIn(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	gh.AddInstallation(1, "acme")
	gh.AddInstallation(2, "other")
	gh.Deny(2, "issues")
	gh.Deny(2, "pull_requests")
	environ := githubEnviron(gh, t.TempDir(), "GHM_OIDC_ISSUER="+fakeoidc.New(t).URL)
	for _, tc := range []struct{ on, want string }{
		{"", ""},
		{"GHM_ARCHIVE_RELEASES=true", ""},
		{"GHM_ARCHIVE_ISSUES=true", "installation 2 (other) does not grant read access to Issues (GHM_ARCHIVE_ISSUES)"},
		{"GHM_ARCHIVE_PULLS=true", "installation 2 (other) does not grant read access to Pull requests (GHM_ARCHIVE_PULLS)"},
	} {
		env := environ
		if tc.on != "" {
			env = append(env[:len(env):len(env)], tc.on)
		}
		code, out, _ := runMain(t, env, "check")
		status, detail := reportLine(t, out, CheckApp)
		if (code == ExitOK) != (tc.want == "") || (status == "ok") != (tc.want == "") || !strings.Contains(detail, tc.want) {
			t.Errorf("%q: exit %d, %s %q", tc.on, code, status, detail)
		}
	}
}

// `serve` with the real wiring: the writer runs the scheduler, which
// discovers through the App and completes a cycle; nothing recovers the
// repositories a second time.
func TestServeRunsTheScheduler(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	gh.AddInstallation(1, "acme")
	gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/skipped"})
	dir := t.TempDir()
	s := startServe(t, githubEnviron(gh, dir, "GHM_EXCLUDE=acme/*"), wireServe, nil)
	c := s.components()
	if !slices.Contains(c.Services(), SchedulerService) {
		t.Fatalf("services = %v", c.Services())
	}
	s.stderr.waitFor(t, "cycle finished")
	row, err := c.State.GetRepo(context.Background(), 10)
	if err != nil || row.Status != "skipped" || row.FullName != "acme/skipped" {
		t.Fatalf("discovered repository = %+v, %v", row, err)
	}
	s.cancel()
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit %d\n%s", code, s.stderr.String())
	}
	logs := s.stderr.String()
	if strings.Count(logs, "startup recovery done") != 1 || !strings.Contains(logs, `"completed":true`) {
		t.Errorf("logs:\n%s", logs)
	}

	// A missing App key stops the writer at startup, with the reason.
	s = startServe(t, githubEnviron(gh, t.TempDir(), "GHM_APP_KEY_FILE=/nonexistent/app.pem"), wireServe, nil)
	if code := s.wait(); code != ExitFailure || !strings.Contains(s.stderr.String(), "read App key") {
		t.Fatalf("exit %d\n%s", code, s.stderr.String())
	}
}
