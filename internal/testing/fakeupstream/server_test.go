package fakeupstream

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
)

func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

// get returns the status and the WWW-Authenticate header of a GET.
func get(t *testing.T, url, user, pass string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, resp.Header.Get("WWW-Authenticate")
}

func TestServerDemandsBasicAuth(t *testing.T) {
	s := New(t)
	r := s.Create("auth")
	r.Commit("main", "one")
	advert := r.URL() + "/info/refs?service=git-upload-pack"

	status, challenge := get(t, advert, "", "")
	if status != http.StatusUnauthorized || !strings.HasPrefix(challenge, "Basic ") {
		t.Fatalf("anonymous request: %d, WWW-Authenticate %q", status, challenge)
	}
	if status, _ := get(t, advert, DefaultUsername, "wrong"); status != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", status)
	}
	if status, _ := get(t, advert, DefaultUsername, DefaultPassword); status != http.StatusOK {
		t.Fatalf("right password: %d", status)
	}
	s.SetCredentials("u", "rotated")
	if status, _ := get(t, advert, DefaultUsername, DefaultPassword); status != http.StatusUnauthorized {
		t.Fatalf("old password after rotation: %d", status)
	}

	seen := s.Seen()
	if len(seen) != 3 || seen[0].Password != "wrong" || seen[1].Password != DefaultPassword {
		t.Fatalf("recorded credentials = %+v", seen)
	}
	reqs := s.Requests()
	if len(reqs) != 1 || !reqs[0].InfoRefs || reqs[0].Seq != 1 {
		t.Fatalf("recorded requests = %+v", reqs)
	}
}

// A real git client clones through the server, askpass and all.
func TestServerServesRealGit(t *testing.T) {
	s := New(t)
	r := s.Create("clone")
	c1 := r.Commit("main", "one")
	c2 := r.Commit("main", "two")
	forced := r.ForcePush("topic", "topic")
	tag := r.AnnotatedTag("v1", c1, "release")
	r.Tag("light", c2)
	r.SetHead("topic")
	r.SetRef("refs/heads/extra", c1)
	r.DeleteRef("refs/heads/extra")

	want := map[string]string{
		"refs/heads/main": c2, "refs/heads/topic": forced, "refs/tags/v1": tag, "refs/tags/light": c2,
	}
	got := r.Refs()
	if len(got) != len(want) {
		t.Fatalf("Refs = %v", got)
	}
	for name, oid := range want {
		if got[name] != oid || r.Rev(name) != oid {
			t.Errorf("%s = %s / %s, want %s", name, got[name], r.Rev(name), oid)
		}
	}
	if r.Rev("refs/heads/extra") != "" || r.Rev(c1+"^") != "" {
		t.Error("Rev resolved something that does not exist")
	}
	if r.Git("rev-parse", c2+"^") != c1 {
		t.Error("Commit did not build on the branch tip")
	}

	var commands []string
	s.OnRequest(func(q Request) {
		if q.Command != "" {
			commands = append(commands, q.Command)
		}
	})
	base := t.TempDir()
	git, err := gitx.New(gitx.Options{
		Home: base, TmpDir: base, ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(base, "clone.git")
	creds := &gitx.Credentials{Username: DefaultUsername, Password: DefaultPassword, Origin: s.URL}
	if _, err := git.Run(context.Background(), gitx.Cmd{
		Args: []string{"clone", "--quiet", "--mirror", r.URL(), clone}, Creds: creds,
	}); err != nil {
		t.Fatalf("clone: %v", err)
	}
	res, err := git.Run(context.Background(), gitx.Cmd{Dir: clone, Args: []string{"rev-parse", "refs/heads/main", "HEAD"}})
	if err != nil || strings.TrimSpace(string(res.Stdout)) != c2+"\n"+forced {
		t.Fatalf("cloned refs = %q, %v", res.Stdout, err)
	}
	if strings.Join(commands, ",") != "ls-refs,fetch" {
		t.Errorf("protocol v2 commands seen = %v", commands)
	}
	if _, err := git.Run(context.Background(), gitx.Cmd{Args: []string{"ls-remote", r.URL()}}); !gitx.IsAuthFailure(err) {
		t.Errorf("ls-remote without credentials: %v", err)
	}
}
