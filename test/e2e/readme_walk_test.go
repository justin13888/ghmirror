//go:build e2e && unix

package e2e

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakemanifest"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/internal/testing/readme"
	"github.com/justin13888/ghmirror/test/e2e/signin"
)

const (
	repoRoot = "../.."
	// readmeURL is the public URL the README's examples use.
	readmeURL = "https://mirror.example.com"
)

// walk is a new user following README.md, with the fakes standing in for
// GitHub and the identity provider. Everything it runs or sets is read from
// the README; the only things it supplies itself are endpoints and
// credentials (and a short poll interval, so the test does not take
// minutes).
type walk struct {
	t   *testing.T
	gh  *fakegithub.Server
	up  *fakeupstream.Server
	idp *fakeoidc.Provider
	fm  *fakemanifest.Server

	// dir is the user's current directory: where `app-manifest` writes and
	// where the checkout's compose.yaml and .env.example are.
	dir string
	// data is the compose volume.
	data string
	// addr is the address the service is published on; base its URL.
	addr, base string
	// env is the environment of the running service; ops its ops address.
	env  []string
	ops  string
	logs *logs

	// repo is the repository filled in for `<owner>/<repo>`; expect says
	// for every repository the App can read whether it is to be mirrored.
	repo     string
	expect   map[string]bool
	upstream map[string]*fakeupstream.Repo
	tips     map[string]string
	// settings are the values of the variables the README has the user set.
	settings map[string]string
	installs map[string]int64
	nextID   int64

	browser *http.Client
	flow    signin.Flow
	cred    string
	// fills are the README's placeholders and what replaces them.
	fills map[string]string
	// at replaces the README's example timestamps.
	at time.Time
	// clone is the directory `git clone` of the mirror created; outputs
	// holds the standard output of each ghmirror subcommand run.
	clone   string
	outputs map[string]string
}

func newWalk(t *testing.T) *walk {
	t.Helper()
	w := &walk{
		t: t, gh: fakegithub.New(t, clock.System{}), up: fakeupstream.New(t), idp: fakeoidc.New(t), fm: fakemanifest.New(t),
		dir: t.TempDir(), data: t.TempDir(), addr: freeAddr(t), nextID: 100,
		expect: map[string]bool{}, upstream: map[string]*fakeupstream.Repo{}, installs: map[string]int64{}, tips: map[string]string{}, settings: map[string]string{},
		fills: map[string]string{}, outputs: map[string]string{},
	}
	w.base = "http://" + w.addr
	w.fills[readmeURL] = w.base
	w.gh.ProtectUpstream(w.up)
	// The App `app-manifest` creates is the one the fake GitHub knows.
	key, err := os.ReadFile(w.gh.KeyFile(false))
	if err != nil {
		t.Fatal(err)
	}
	w.fm.IssueApp(fakegithub.AppID, string(key))
	// "In a checkout of this repository".
	for _, name := range []string{"compose.yaml", ".env.example"} {
		w.copyFile(filepath.Join(repoRoot, name), filepath.Join(w.dir, name))
	}
	browser, err := signin.NewClient(nil)
	if err != nil {
		t.Fatal(err)
	}
	w.browser, w.flow = browser, signin.Flow{Client: browser, PublicURL: w.base}
	return w
}

func (w *walk) section(headings ...string) []readme.Section {
	w.t.Helper()
	s, err := readme.Load(filepath.Join(repoRoot, "README.md"), headings...)
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *walk) copyFile(from, to string) {
	w.t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// addRepo gives the App a repository with two commits on main.
func (w *walk) addRepo(name string, mirrored bool, change func(*fakegithub.Repo)) {
	owner, _, _ := strings.Cut(name, "/")
	inst, ok := w.installs[owner]
	if !ok {
		inst = int64(len(w.installs) + 1)
		w.installs[owner] = inst
		w.gh.AddInstallation(inst, owner)
	}
	u := w.up.Create(name)
	u.Commit("main", "one")
	w.tips[name] = u.Commit("main", "two")
	w.nextID++
	r := fakegithub.Repo{ID: w.nextID, FullName: name}
	if change != nil {
		change(&r)
	}
	w.gh.AddRepo(inst, r)
	w.expect[name], w.upstream[name] = mirrored, u
}

// setEnv sets a variable in the user's .env. The variable must be one
// .env.example offers: there as an empty or example assignment, or shown
// commented out.
func (w *walk) setEnv(name, value string) {
	w.t.Helper()
	path := filepath.Join(w.dir, ".env")
	data, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatalf("the README sets %s before it creates .env: %v", name, err)
	}
	line := regexp.MustCompile(`(?m)^#?` + regexp.QuoteMeta(name) + `=.*$`)
	if !line.Match(data) {
		w.t.Fatalf("the README has the user set %s, which .env.example does not list", name)
	}
	data = line.ReplaceAllLiteral(data, []byte(name+"="+value))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// composeUp does what `podman compose up -d` does with compose.yaml, with
// the binary in place of the container: the service's environment is
// env_file plus `environment`, and a container path is the host path its
// volume mounts there.
func (w *walk) composeUp() {
	w.t.Helper()
	var file struct {
		Services map[string]struct {
			EnvFile     string            `yaml:"env_file"`
			Environment map[string]string `yaml:"environment"`
			Volumes     []string          `yaml:"volumes"`
		} `yaml:"services"`
	}
	data, err := os.ReadFile(filepath.Join(w.dir, "compose.yaml"))
	if err != nil {
		w.t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		w.t.Fatalf("compose.yaml: %v", err)
	}
	svc, ok := file.Services["ghmirror"]
	if !ok || svc.EnvFile == "" {
		w.t.Fatal("compose.yaml: no service `ghmirror` with an env_file")
	}
	env := map[string]string{}
	dotenv, err := os.ReadFile(filepath.Join(w.dir, svc.EnvFile))
	if err != nil {
		w.t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(dotenv), "\n") {
		if name, value, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			env[name] = value
		}
	}
	for name, value := range svc.Environment {
		env[name] = value
	}
	for _, volume := range svc.Volumes {
		parts := strings.Split(volume, ":")
		host := w.data // a named volume
		if strings.Contains(parts[0], "/") {
			host = filepath.Join(w.dir, parts[0])
			if _, err := os.Stat(host); err != nil {
				w.t.Fatalf("compose.yaml mounts %s, which the README's steps did not create: %v", parts[0], err)
			}
		}
		for name, value := range env {
			if value == parts[1] {
				env[name] = host
			}
		}
	}
	// What the test stands in for: GitHub, and the two published ports.
	env["GHM_GITHUB_URL"], env["GHM_GITHUB_API_URL"] = w.up.URL, w.gh.URL
	env["GHM_HTTP_ADDR"], env["GHM_OPS_ADDR"] = w.addr, "127.0.0.1:0"
	w.env = []string{"PATH=" + os.Getenv("PATH")}
	for name, value := range env {
		w.env = append(w.env, name+"="+value)
	}

	cmd := exec.Command(build(w.t)) // the image's entrypoint: no subcommand
	cmd.Env = w.env
	stderr, err := cmd.StderrPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	w.logs = &logs{changed: make(chan struct{}, 1)}
	exited := make(chan struct{})
	go func() {
		w.logs.collect(stderr)
		_ = cmd.Wait()
		close(exited)
	}()
	w.t.Cleanup(func() { _ = cmd.Process.Kill() })
	// A configuration the binary refuses ends the process: fail with what
	// it said rather than wait for a log record that never comes.
	for w.logs.record("all services started") == nil {
		select {
		case <-exited:
			w.t.Fatalf("the service configured as the README says did not start:\n%s", w.logs.String())
		case <-w.logs.changed:
		case <-time.After(deadline):
			w.t.Fatalf("the service did not start within %s:\n%s", deadline, w.logs.String())
		}
	}
	w.ops, _ = w.logs.record("ops server listening")["addr"].(string)
}

var (
	placeholder = regexp.MustCompile(`<[a-z][a-z /-]*>`)
	rfc3339     = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ`)
)

// fill replaces the README's placeholders and example values. One it has no
// value for fails the test: the README asks for something the walkthrough
// does not know how to get.
func (w *walk) fill(text string) string {
	w.t.Helper()
	for from, to := range w.fills {
		text = strings.ReplaceAll(text, from, to)
	}
	if !w.at.IsZero() {
		text = rfc3339.ReplaceAllString(text, w.at.UTC().Format(time.RFC3339))
	}
	if left := placeholder.FindString(text); left != "" {
		w.t.Fatalf("the README uses the placeholder %s here, which nothing before it explains how to fill: %s", left, text)
	}
	return text
}

// The two ways the README runs ghmirror inside the deployment.
var inService = [][]string{
	{"kubectl", "-n", "ghmirror", "exec", "ghmirror-0", "--"},
	{"podman", "compose", "exec", "ghmirror"},
}

// run executes one command line of the README as written, placeholders
// filled: `ghmirror` inside the deployment is the binary with the service's
// environment, `git` is git as a user without configuration has it, and
// `> file` is a redirect into the working directory. Anything else fails
// the test, so a new kind of command cannot go unexecuted.
func (w *walk) run(line string) {
	w.t.Helper()
	args := strings.Fields(w.fill(line))
	redirect := ""
	if n := len(args); n > 2 && args[n-2] == ">" {
		redirect, args = filepath.Join(w.dir, args[n-1]), args[:n-2]
	}
	inside := false
	for _, prefix := range inService {
		if len(args) > len(prefix) && slices.Equal(args[:len(prefix)], prefix) {
			args, inside = args[len(prefix):], true
		}
	}
	var cmd *exec.Cmd
	switch {
	case args[0] == "ghmirror" && inside && len(args) > 1:
		cmd = exec.Command(build(w.t), args[1:]...)
		cmd.Env = w.env
		if args[1] != "check" {
			// "with only GHM_DATA_DIR set"
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GHM_DATA_DIR=" + w.data}
		}
	case args[0] == "git" && len(args) > 1:
		cmd = exec.Command("git", args[1:]...)
		cmd.Dir = w.dir
		if args[1] != "clone" {
			cmd.Dir = w.clone
		}
		// Git asks for a user name and a password: the user types
		// anything, then the clone credential.
		askpass := filepath.Join(w.t.TempDir(), "askpass")
		if err := os.WriteFile(askpass, []byte("#!/bin/sh\ncase \"$1\" in Username*) echo anything ;; *) echo \"$GHM_CREDENTIAL\" ;; esac\n"), 0o700); err != nil { //nolint:gosec // G306: a script
			w.t.Fatal(err)
		}
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + w.t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=" + askpass, "GHM_CREDENTIAL=" + w.cred,
		}
	default:
		w.t.Fatalf("the README has a command the walkthrough does not know how to follow: %s", line)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		w.t.Fatalf("the README's command failed: %s\n(run as %s)\n%v\n%s%s", line, strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	w.t.Logf("$ %s\n%s", strings.Join(args, " "), stderr.String())
	if redirect != "" {
		if err := os.WriteFile(redirect, stdout.Bytes(), 0o600); err != nil {
			w.t.Fatal(err)
		}
	}
	if args[0] == "ghmirror" {
		w.outputs[args[1]] = stdout.String()
	} else if args[1] == "clone" && w.clone == "" {
		w.clone = filepath.Join(w.dir, strings.TrimSuffix(filepath.Base(args[len(args)-1]), ".git"))
	}
}

// rev is a commit of a repository on the user's machine.
func (w *walk) rev(dir, name string) string {
	w.t.Helper()
	out, err := git(w.t, dir, "rev-parse", "--verify", name)
	if err != nil {
		w.t.Fatalf("%s has no %s: %s", dir, name, out)
	}
	return out
}

// until polls the service for a condition.
func (w *walk) until(what string, ok func() bool) {
	w.t.Helper()
	stop := time.Now().Add(deadline)
	for !ok() {
		if time.Now().After(stop) {
			w.t.Fatalf("%s did not happen within %v:\n%s", what, deadline, w.logs.String())
		}
		time.Sleep(50 * time.Millisecond) // polling another process
	}
}

func (w *walk) get(path string) page {
	w.t.Helper()
	return getPage(w.t, w.browser, w.base+path)
}

// link fails unless the page has a link or button with that text, and
// returns the link's target.
func (w *walk) link(p page, text, where string) string {
	w.t.Helper()
	m := regexp.MustCompile(fmt.Sprintf(`<a [^>]*href="([^"]+)"[^>]*>%s</a>`, regexp.QuoteMeta(text))).FindStringSubmatch(p.body)
	if m == nil {
		w.t.Fatalf("the README says %s has %q; it does not:\n%s", where, text, p.body)
	}
	return m[1]
}
