//go:build e2e && unix

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// A new user reaches a working mirror using only the README: every command,
// setting, page and link the test uses is read out of README.md, so a
// command form, flag, variable or route the README gets wrong fails here.
// The Kubernetes path of the same README is run by `mise run e2e:k8s`.
func TestAcceptance_ReadmeOnly(t *testing.T) {
	w := newWalk(t)
	w.createApp()
	w.runCompose()
	w.useIt()
	w.recoverHistory()
	w.everyNameExists()
}

var (
	startURL  = regexp.MustCompile(`http://\S+/start/\S+`)
	formField = regexp.MustCompile(`<form method="post" action="([^"]+)">\s*<input type="hidden" name="manifest" value="([^"]+)">`)
	valueFlag = regexp.MustCompile(`^--[a-z-]+ <[a-z]+>$`)
)

// "Create the GitHub App": the `app-manifest` command as the README runs it
// in the container, here with the binary and the container's /out being the
// current directory.
func (w *walk) createApp() {
	t := w.t
	sec := w.section("Create the GitHub App")[0]
	var args []string
	for _, c := range sec.Commands() {
		switch fields := strings.Fields(c.Line); {
		case slices.Contains(fields, "app-manifest"):
			args = fields
		case strings.HasPrefix(c.Line, "podman login "):
		default:
			t.Fatalf("the README has a command the walkthrough does not know how to follow: %s", c.Line)
		}
	}
	at := slices.Index(args, "app-manifest")
	mount := slices.Index(args, "-v")
	if at < 1 || mount < 0 || !strings.HasPrefix(args[at-1], "ghcr.io/justin13888/ghmirror") {
		t.Fatalf("no `podman run ... -v <dir>:<path> ghcr.io/justin13888/ghmirror app-manifest ...` in %q", sec.Title)
	}
	// The command listens on loopback only; a published port cannot reach
	// that inside a container.
	if n := slices.Index(args, "--network"); n < 0 || args[n+1] != "host" || slices.Contains(args, "-p") {
		t.Errorf("the README runs app-manifest without --network host: its page would be unreachable")
	}
	volume := strings.Split(strings.Trim(args[mount+1], `"`), ":")
	if volume[0] != "$PWD" {
		t.Fatalf("the README mounts %s, not the current directory", volume[0])
	}
	sub := args[at:]
	for i, arg := range sub {
		if arg == volume[1] {
			sub[i] = w.dir
		}
	}
	cmd := exec.Command(build(t), append(sub, "--github-url", w.fm.URL, "--github-api-url", w.fm.URL)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	printed := make(chan string, 1)
	go func() {
		defer close(printed)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if u := startURL.FindString(scanner.Text()); u != "" {
				printed <- u
			}
		}
	}()
	var start string
	select {
	case start = <-printed:
	case <-time.After(deadline):
	}
	if start == "" {
		t.Fatalf("`%s` printed no URL to open:\n%s", strings.Join(sub, " "), stderr.String())
	}
	// "Open the URL it prints in a browser on the same machine and confirm."
	client := &http.Client{Timeout: deadline}
	form := formField.FindStringSubmatch(getPage(t, client, start).body)
	if form == nil {
		t.Fatalf("no form at %s", start)
	}
	resp, err := client.PostForm(html.UnescapeString(form[1]), url.Values{"manifest": {html.UnescapeString(form[2])}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("confirming the App ended in %s", resp.Status)
	}
	<-printed // the command has closed its output
	if err := cmd.Wait(); err != nil {
		t.Fatalf("app-manifest: %v\n%s", err, stderr.String())
	}

	// The files the README says it saves, and the flags it mentions.
	usage, err := exec.Command(build(t), "help", "app-manifest").Output()
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, code := range sec.Inline() {
		switch {
		case strings.HasPrefix(code, "ghmirror-app"):
			files++
			if _, err := os.Stat(filepath.Join(w.dir, code)); err != nil {
				t.Errorf("the README says app-manifest saves %s: %v", code, err)
			}
		case valueFlag.MatchString(code) && !strings.Contains(string(usage), "["+code+"]"):
			t.Errorf("the README mentions `%s`, which app-manifest does not take:\n%s", code, usage)
		}
	}
	if files != 2 {
		t.Errorf("the README names %d files written by app-manifest, want the ID and the key", files)
	}
	id, err := os.ReadFile(filepath.Join(w.dir, "ghmirror-app-id"))
	if err != nil {
		t.Fatal(err)
	}
	w.settings["GHM_APP_ID"] = strings.TrimSpace(string(id))
}

var envName = regexp.MustCompile(`\bGHM_[A-Z0-9_]+\b`)

// "Compose": the block's commands in order, in the user's directory.
func (w *walk) runCompose() {
	t := w.t
	// What the user knows by now, for the settings the README has them set.
	w.settings["GHM_PUBLIC_URL"], w.settings["GHM_OIDC_ISSUER"], w.settings["GHM_OIDC_CLIENT_ID"] = w.base, w.idp.URL, w.idp.ClientID
	started := false
	for _, c := range w.section("Compose")[0].Commands() {
		fields := strings.Fields(c.Line)
		switch {
		case fields[0] == "cp" && len(fields) == 3:
			w.copyFile(filepath.Join(w.dir, fields[1]), filepath.Join(w.dir, fields[2]))
			for _, name := range envName.FindAllString(c.Comment, -1) {
				value, ok := w.settings[name]
				if !ok {
					t.Fatalf("the README has the user set %s; the walkthrough has no value for it", name)
				}
				w.setEnv(name, value)
			}
		case fields[0] == "mkdir" && len(fields) == 3 && fields[1] == "-p":
			if err := os.MkdirAll(filepath.Join(w.dir, fields[2]), 0o700); err != nil {
				t.Fatal(err)
			}
		case strings.HasPrefix(c.Line, "podman unshare chown "):
			// Ownership for the container's user; the binary runs as us.
		case c.Line == "podman compose up -d":
			// The user has read "Configuration" by now.
			w.configure()
			w.composeUp()
			started = true
		default:
			t.Fatalf("the README has a command the walkthrough does not know how to follow: %s", c.Line)
		}
	}
	if !started {
		t.Fatal("the README's compose steps never start the service")
	}
}

var upperCase = regexp.MustCompile(`[A-Z]`)

// configure applies the example of "Configuration" the way that section
// says compose users do (the same settings as GHM_* variables in .env), and
// gives the App repositories on both sides of every rule in it.
func (w *walk) configure() {
	t := w.t
	blocks := w.section("Configuration")[0].Blocks("yaml")
	if len(blocks) != 1 {
		t.Fatalf("%d YAML examples in the README's configuration section, want one", len(blocks))
	}
	var example struct {
		Include      []string `yaml:"include"`
		Exclude      []string `yaml:"exclude"`
		SkipArchived bool     `yaml:"skipArchived"`
		SkipForks    bool     `yaml:"skipForks"`
	}
	var all map[string]any
	if err := yaml.Unmarshal([]byte(blocks[0]), &all); err != nil {
		t.Fatalf("the README's configuration example: %v", err)
	}
	if err := yaml.Unmarshal([]byte(blocks[0]), &example); err != nil || len(example.Include) == 0 {
		t.Fatalf("the README's configuration example has no include globs (%v)", err)
	}
	for name, value := range all {
		if list, ok := value.([]any); ok {
			items := make([]string, len(list))
			for i, item := range list {
				items[i] = fmt.Sprint(item)
			}
			value = strings.Join(items, ",")
		}
		env := "GHM_" + strings.ToUpper(upperCase.ReplaceAllStringFunc(name, func(s string) string { return "_" + s }))
		w.setEnv(env, fmt.Sprint(value))
	}
	// Not from the README: the default of two minutes between cycles would
	// make the test wait that long for the force-push to be seen.
	w.setEnv("GHM_POLL_INTERVAL", "1s")

	glob := func(pattern, with string) string { return strings.ReplaceAll(pattern, "*", with) }
	for _, pattern := range example.Include {
		w.addRepo(glob(pattern, "app"), true, nil)
	}
	w.repo = glob(example.Include[0], "app")
	w.fills["<owner>/<repo>"] = w.repo
	for _, pattern := range example.Exclude {
		w.addRepo(glob(pattern, "x"), false, nil)
	}
	if example.SkipArchived {
		w.addRepo(glob(example.Include[0], "retired"), false, func(r *fakegithub.Repo) { r.Archived = true })
	}
	if example.SkipForks {
		w.addRepo(glob(example.Include[0], "forked"), false, func(r *fakegithub.Repo) { r.Fork = true })
	}
	w.addRepo("elsewhere/tool", false, nil) // matched by no include glob
}

// "Use it": sign in, look around, clone with a clone credential, and ask
// `check` what is mirrored.
func (w *walk) useIt() {
	t := w.t
	sec := w.section("Use it")[0]
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	if err := w.flow.SignIn(ctx); err != nil {
		t.Fatalf("open the public URL and sign in: %v", err)
	}
	w.until("the first sync of "+w.repo, func() bool { return strings.Contains(w.get("/"+w.repo).body, "On <strong>main</strong>") })
	front := w.get("/")
	for _, label := range sec.Bold() {
		w.link(front, label, "the front page")
	}
	for name, mirrored := range w.expect {
		if mirrored && !strings.Contains(front.body, ">"+name+"</a>") {
			t.Errorf("the front page does not list %s:\n%s", name, front.body)
		}
	}
	var err error
	if w.cred, err = w.flow.Credential(ctx); err != nil {
		t.Fatalf("create a clone credential: %v", err)
	}
	for _, c := range sec.Commands() {
		w.run(c.Line)
	}
	for _, code := range sec.Inline() {
		if strings.Contains(code, " ghmirror ") {
			w.run(code) // the compose form of the same command
		}
	}
	if w.clone == "" || w.rev(w.clone, "HEAD") != w.tips[w.repo] {
		t.Fatalf("the README's `git clone` left no clone of %s at its tip %s", w.repo, w.tips[w.repo])
	}
	report := w.outputs["check"]
	if !strings.Contains(report, " 0 failed") {
		t.Errorf("`ghmirror check` reports failures:\n%s", report)
	}
	for name, mirrored := range w.expect {
		want := "skip " + name + " ("
		if mirrored {
			want = "mirror " + name + "\n"
		}
		if !strings.Contains(report, want) {
			t.Errorf("`ghmirror check` does not say %q:\n%s", strings.TrimSpace(want), report)
		}
	}
}
