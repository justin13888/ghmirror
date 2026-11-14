//go:build e2e && unix

package e2e

import (
	"html"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/readme"
)

var (
	archived   = regexp.MustCompile(`kept as <code>(refs/ghmirror/archive/(\d+)/heads/([^<]+))</code>[^<]*</span>\s*<pre><code>([^<]+)</code></pre>`)
	snapshotAt = regexp.MustCompile(`href="(/[^"]+/-/snapshot/(\d+))"`)
)

// "Recover something": after upstream rewrites a branch, get the old tip
// back each way the README describes.
func (w *walk) recoverHistory() {
	t := w.t
	sec := w.section("Recover")[0]
	old := w.tips[w.repo]
	w.upstream[w.repo].ForcePush("main", "rewritten")

	// "Open the repository's History tab."
	historyURL := w.link(w.get("/"+w.repo), "History", "a repository's page")
	var history page
	var entry []string
	w.until("the force-push to appear in History", func() bool {
		history = w.get(historyURL)
		entry = archived.FindStringSubmatch(history.body)
		return entry != nil
	})
	w.fills["<timestamp>"], w.fills["<branch>"] = entry[2], entry[3]
	// The oldest snapshot is the repository as first mirrored; its time
	// stands in for the README's example timestamps.
	snapshots := snapshotAt.FindAllStringSubmatch(history.body, -1)
	oldest := snapshots[len(snapshots)-1]
	seconds, err := strconv.ParseInt(oldest[2], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	w.at = time.Unix(seconds, 0)

	commands := sec.Commands()
	if len(commands) == 0 || !strings.HasPrefix(commands[0].Line, "git fetch ") {
		t.Fatalf("the README's first recovery command is not the `git fetch` of an archived ref")
	}
	// The page shows the command the README shows (which also names a
	// local branch to put the result in).
	if shown := html.UnescapeString(entry[4]); !strings.HasPrefix(w.fill(commands[0].Line), shown+":") {
		t.Errorf("History shows %q; the README's command, filled in, is %q", shown, w.fill(commands[0].Line))
	}
	for _, c := range commands {
		w.run(c.Line)
	}
	if got := w.rev(w.clone, "refs/heads/recovered"); got != old {
		t.Errorf("the archived ref fetched as the README says is %s, the overwritten tip was %s", got, old)
	}
	if !strings.Contains(w.outputs["refs-at"], old+" refs/heads/main\n") {
		t.Errorf("`ghmirror refs-at` at the first snapshot does not have main at %s:\n%s", old, w.outputs["refs-at"])
	}
	if got := w.rev(filepath.Join(w.dir, "repo"), "refs/remotes/origin/main"); got != old {
		t.Errorf("the clone of the exported bundle has main at %s, want %s", got, old)
	}

	// "In History open a snapshot and choose Download a bundle of this
	// snapshot, or ask for any time at <URL>."
	labels := sec.Bold()
	if len(labels) == 0 {
		t.Fatal("the README names no link to download a bundle")
	}
	target := w.link(w.get(oldest[1]), labels[len(labels)-1], "a snapshot's page")
	fromPage, err := url.Parse(w.base + html.UnescapeString(target))
	if err != nil {
		t.Fatal(err)
	}
	direct := 0
	for _, code := range sec.Inline() {
		if !strings.HasPrefix(code, readmeURL) {
			continue
		}
		direct++
		fromReadme, err := url.Parse(w.fill(code))
		if err != nil {
			t.Fatal(err)
		}
		if fromReadme.Path != fromPage.Path || fromReadme.Query().Encode() != fromPage.Query().Encode() {
			t.Errorf("the README's bundle URL is %s; the page links to %s", fromReadme, fromPage)
		}
		bundle := getPage(t, w.browser, fromReadme.String())
		if bundle.status != http.StatusOK || !strings.HasPrefix(bundle.body, "# v2 git bundle\n") {
			t.Fatalf("GET %s: %d, not a bundle", fromReadme, bundle.status)
		}
		// "A bundle is one file that `git clone` accepts in place of a URL."
		file := filepath.Join(w.dir, "downloaded.bundle")
		if err := os.WriteFile(file, []byte(bundle.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := git(t, w.dir, "clone", "--quiet", file, "downloaded"); err != nil {
			t.Fatalf("git clone of the downloaded bundle: %v\n%s", err, out)
		}
		if got := w.rev(filepath.Join(w.dir, "downloaded"), "refs/remotes/origin/main"); got != old {
			t.Errorf("the downloaded bundle has main at %s, want %s", got, old)
		}
	}
	if direct != 1 {
		t.Errorf("the README gives %d bundle URLs, want one", direct)
	}
}

var (
	publicPath = regexp.MustCompile(`^<publicUrl>(/\S+)$`)
	opsPath    = regexp.MustCompile(`^/[a-z]+$`)
)

// Every setting and route the README names anywhere exists.
func (w *walk) everyNameExists() {
	t := w.t
	whole, err := readme.Whole(filepath.Join(repoRoot, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	// An unknown GHM_* variable is the first thing any command refuses.
	names := envName.FindAllString(whole.Body, -1)
	cmd := exec.Command(build(t), "refs-at", w.repo, "2026-01-01T00:00:00Z")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for _, name := range names {
		cmd.Env = append(cmd.Env, name+"=x")
	}
	if out, err := cmd.CombinedOutput(); len(names) < 5 || err == nil || strings.Contains(string(out), "unknown environment variable") {
		t.Errorf("the README names %d GHM_* variables; with all of them set ghmirror says:\n%s", len(names), out)
	}
	routes := 0
	for _, code := range whole.Inline() {
		if m := publicPath.FindStringSubmatch(code); m != nil {
			routes++
			if got := w.get(m[1]); got.status == http.StatusNotFound {
				t.Errorf("the README names the route %s, which does not exist", m[1])
			}
		}
	}
	for _, code := range w.section("Monitoring")[0].Inline() {
		if opsPath.MatchString(code) {
			routes++
			if got := getPage(t, &http.Client{Timeout: deadline}, "http://"+w.ops+code); got.status != http.StatusOK {
				t.Errorf("the README names %s on the ops port: %d", code, got.status)
			}
		}
	}
	if routes < 2 {
		t.Errorf("only %d routes recognised in the README", routes)
	}
}
