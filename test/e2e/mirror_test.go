//go:build e2e && unix

package e2e

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// metric returns the value of the first sample whose line starts with the
// series (name and labels as Prometheus prints them); ok is false when it
// is absent.
func metric(body, series string) (float64, bool) {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	return v, err == nil
}

// The real binary mirrors: `serve` against a fake GitHub API and a fake git
// upstream discovers the repositories, clones the ones the filter allows
// with installation tokens, reports a completed cycle on /metrics, and
// leaves a data directory `refs-at` can read.
func TestServeMirrorsWhatTheAppCanRead(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	up := fakeupstream.New(t)
	gh.ProtectUpstream(up)
	gh.AddInstallation(1, "acme")
	tips := map[int64]string{}
	for id, name := range map[int64]string{10: "acme/app", 11: "acme/lib", 12: "acme/secret-plans"} {
		u := up.Create(name)
		u.Commit("main", "one")
		tips[id] = u.Commit("main", "two")
		gh.AddRepo(1, fakegithub.Repo{ID: id, FullName: name})
	}
	data := t.TempDir()
	env := []string{
		"GHM_APP_ID=" + strconv.Itoa(fakegithub.AppID),
		"GHM_APP_KEY_FILE=" + gh.KeyFile(true),
		"GHM_GITHUB_API_URL=" + gh.URL,
		"GHM_GITHUB_URL=" + up.URL,
		"GHM_EXCLUDE=acme/secret-*",
	}
	p := serve(t, data, env...)

	// The first cycle starts at once; wait for it to complete.
	client := &http.Client{Timeout: deadline}
	var metrics string
	stop := time.Now().Add(deadline)
	for {
		resp, err := client.Get("http://" + p.addr + "/metrics")
		if err != nil {
			t.Fatalf("GET /metrics: %v\n%s", err, p.logs.String())
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		metrics = string(body)
		if v, ok := metric(metrics, "ghmirror_sync_last_completed_cycle_timestamp_seconds"); ok && v > 0 {
			break
		}
		if time.Now().After(stop) {
			t.Fatalf("no completed cycle within %v:\n%s", deadline, p.logs.String())
		}
		time.Sleep(50 * time.Millisecond) // polling another process
	}
	for series, want := range map[string]float64{
		`ghmirror_repos{status="ok"}`:                       2,
		`ghmirror_repos{status="skipped"}`:                  1,
		`ghmirror_sync_repo_outcomes_total{outcome="ok"}`:   2,
		`ghmirror_discovery_runs_total{outcome="complete"}`: 1,
		`ghmirror_writer`:                                   1,
		`ghmirror_sync_paused{reason="disk"}`:               0,
	} {
		if got, ok := metric(metrics, series); !ok || got != want {
			t.Errorf("%s = %v (present: %v), want %v", series, got, ok, want)
		}
	}
	if _, failed := metric(metrics, `ghmirror_sync_repo_outcomes_total{outcome="error"}`); failed {
		t.Errorf("a sync failed:\n%s", p.logs.String())
	}

	// Mirrored by ID; the excluded repository has no directory at all.
	entries, err := os.ReadDir(filepath.Join(data, "repos"))
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range entries {
		dirs = append(dirs, e.Name())
	}
	if strings.Join(dirs, ",") != "10.git,11.git" {
		t.Fatalf("repos/ holds %v, want 10.git and 11.git", dirs)
	}
	for _, id := range []int64{10, 11} {
		dir := filepath.Join(data, "repos", strconv.FormatInt(id, 10)+".git")
		out, err := exec.Command("git", "--git-dir", dir, "rev-parse", "refs/heads/main").Output()
		if err != nil || strings.TrimSpace(string(out)) != tips[id] {
			t.Errorf("repository %d: main = %q, %v; want %s", id, out, err, tips[id])
		}
	}
	for _, path := range up.Paths() {
		if strings.HasPrefix(path, "/acme/secret-plans.git/") {
			t.Fatalf("the excluded repository was fetched: %s", path)
		}
	}
	for _, tok := range gh.Tokens() {
		if strings.Contains(p.logs.String(), tok) {
			t.Fatal("an installation token is in the logs")
		}
	}

	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.exited:
		if err != nil {
			t.Fatalf("serve exited with %v:\n%s", err, p.logs.String())
		}
	case <-time.After(deadline):
		t.Fatalf("serve did not exit:\n%s", p.logs.String())
	}

	// The data directory answers `refs-at` afterwards, by name.
	cmd := exec.Command(build(t), "refs-at", "acme/app", time.Now().Add(time.Minute).UTC().Format(time.RFC3339))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GHM_DATA_DIR=" + data}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("refs-at: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), tips[10]+" refs/heads/main") {
		t.Fatalf("refs-at printed:\n%s", stdout.String())
	}
}
