package gitx

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	AskpassMain()
	os.Exit(m.Run())
}

// script writes an executable shell script that stands in for git.
func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-git")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func runner(t *testing.T, opts Options) *Runner {
	t.Helper()
	dir := t.TempDir()
	if opts.Home == "" {
		opts.Home = filepath.Join(dir, "home")
	}
	if opts.TmpDir == "" {
		opts.TmpDir = filepath.Join(dir, "tmp")
	}
	opts.ExtraEnv = append(opts.ExtraEnv, "GORACE=atexit_sleep_ms=0")
	r, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New accepted empty options")
	}
	if _, err := New(Options{Home: "/h"}); err == nil {
		t.Error("New accepted a missing TmpDir")
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := New(Options{Home: "/h", TmpDir: "/t"}); err == nil {
		t.Error("New found git in an empty PATH")
	}
}

// The child sees exactly the allowlisted variables, whatever the parent has.
func TestEnvironmentIsAllowlisted(t *testing.T) {
	for _, kv := range []string{
		"GIT_TRACE=1", "GIT_CURL_VERBOSE=1", "GIT_TRACE_PACKET=1", "GIT_DIR=/elsewhere",
		"GIT_SSH_COMMAND=evil", "GIT_CONFIG_COUNT=1", "SSH_ASKPASS=/x", "AWS_SECRET_ACCESS_KEY=hunter2",
		"HOME=/root", "TMPDIR=/var/tmp", "LANG=de_DE.UTF-8",
	} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	r := runner(t, Options{GitPath: script(t, "env"), Home: "/data/.ghmirror/home", TmpDir: "/data/.ghmirror/tmp"})
	names := func(c Cmd) ([]string, map[string]string) {
		t.Helper()
		res, err := r.Run(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		vars := map[string]string{}
		var keys []string
		for line := range strings.SplitSeq(strings.TrimSpace(string(res.Stdout)), "\n") {
			k, v, _ := strings.Cut(line, "=")
			if k == "PWD" || k == "SHLVL" || k == "_" || k == "OLDPWD" { // added by sh itself
				continue
			}
			vars[k] = v
			keys = append(keys, k)
		}
		slices.Sort(keys)
		return keys, vars
	}

	keys, vars := names(Cmd{Args: []string{"anything"}})
	want := []string{
		"GIT_AUTHOR_EMAIL", "GIT_AUTHOR_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_NAME",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT", "GORACE",
		"HOME", "LANG", "LC_ALL", "PATH", "TMPDIR",
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("child environment =\n %v\nwant\n %v", keys, want)
	}
	for k, v := range map[string]string{
		"HOME": "/data/.ghmirror/home", "TMPDIR": "/data/.ghmirror/tmp", "LANG": "C",
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_TERMINAL_PROMPT": "0",
		"PATH": os.Getenv("PATH"),
	} {
		if vars[k] != v {
			t.Errorf("%s = %q, want %q", k, vars[k], v)
		}
	}

	// Credentials and per-call variables are added, nothing else.
	keys, vars = names(Cmd{
		Args:  []string{"anything"},
		Env:   []string{"GIT_COMMITTER_DATE=@5 +0000"},
		Creds: &Credentials{Username: "x-access-token", Password: "tok"},
	})
	extra := []string{"GHMIRROR_ASKPASS", "GHMIRROR_ASKPASS_PASSWORD", "GHMIRROR_ASKPASS_USERNAME", "GIT_ASKPASS", "GIT_COMMITTER_DATE"}
	for _, k := range extra {
		if !slices.Contains(keys, k) {
			t.Errorf("%s missing from an authenticated child's environment", k)
		}
	}
	if len(keys) != len(want)+len(extra) {
		t.Errorf("authenticated child environment = %v", keys)
	}
	exe, _ := os.Executable()
	if vars["GIT_ASKPASS"] != exe || vars["GHMIRROR_ASKPASS_PASSWORD"] != "tok" || vars["GHMIRROR_ASKPASS"] != "1" {
		t.Errorf("askpass variables = %v", vars)
	}
}

func TestDefaultPathWhenParentHasNone(t *testing.T) {
	t.Setenv("PATH", "")
	env := baseEnv("/h", "/t")
	if env[0] != "PATH="+defaultPath {
		t.Fatalf("PATH entry = %q", env[0])
	}
}

func TestRunIO(t *testing.T) {
	r := runner(t, Options{GitPath: script(t, `
case "$1" in
  echo) cat ;;
  args) printf '%s\n' "$@" ;;
  pwd) pwd ;;
  fail) echo "fatal: it broke" >&2; exit 3 ;;
esac`)})
	ctx := context.Background()

	res, err := r.Run(ctx, Cmd{Args: []string{"echo"}, Stdin: strings.NewReader("hello\n")})
	if err != nil || string(res.Stdout) != "hello\n" {
		t.Fatalf("stdin -> stdout: %q, %v", res.Stdout, err)
	}
	// Arguments reach the child verbatim: no shell, no splitting.
	res, err = r.Run(ctx, Cmd{Args: []string{"args", "a b", "$(id)", "--end-of-options", "-x"}})
	if err != nil || string(res.Stdout) != "args\na b\n$(id)\n--end-of-options\n-x\n" {
		t.Fatalf("argv = %q, %v", res.Stdout, err)
	}
	dir := t.TempDir()
	res, err = r.Run(ctx, Cmd{Args: []string{"pwd"}, Dir: dir})
	if got, _ := filepath.EvalSymlinks(strings.TrimSpace(string(res.Stdout))); err != nil || got != mustEval(t, dir) {
		t.Fatalf("working directory = %q, %v", res.Stdout, err)
	}
	// Streaming: nothing is captured.
	var out bytes.Buffer
	res, err = r.Run(ctx, Cmd{Args: []string{"echo"}, Stdin: strings.NewReader("stream"), Stdout: &out})
	if err != nil || res.Stdout != nil || out.String() != "stream" {
		t.Fatalf("streaming: captured %q, wrote %q, %v", res.Stdout, out.String(), err)
	}

	_, err = r.Run(ctx, Cmd{Args: []string{"fail"}})
	var gitErr *Error
	if !errors.As(err, &gitErr) || gitErr.ExitCode != 3 || gitErr.Command != "fail" || ExitCode(err) != 3 {
		t.Fatalf("failure = %#v", err)
	}
	if got := err.Error(); got != "git fail: exit status 3: fatal: it broke" {
		t.Fatalf("error text = %q", got)
	}
	if ExitCode(nil) != 0 || ExitCode(errors.New("other")) != -1 {
		t.Fatal("ExitCode of nil or foreign errors is wrong")
	}

	if _, err := r.Run(ctx, Cmd{}); err == nil || ExitCode(err) != -1 {
		t.Fatalf("Run without arguments: %v", err)
	}
	missing := runner(t, Options{GitPath: filepath.Join(dir, "no-such-git")})
	if _, err := missing.Run(ctx, Cmd{Args: []string{"version"}}); err == nil || ExitCode(err) != -1 {
		t.Fatalf("Run of a missing executable: %v", err)
	}
	if _, err := missing.Run(ctx, Cmd{Args: []string{"version"}, Stdin: strings.NewReader("x")}); err == nil {
		t.Fatal("Run of a missing executable with stdin succeeded")
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	out, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStderrIsBoundedAndRedacted(t *testing.T) {
	// A child that prints its credentials in every form, then a lot of noise.
	r := runner(t, Options{GitPath: script(t, `
echo "user=$GHMIRROR_ASKPASS_USERNAME pass=$GHMIRROR_ASKPASS_PASSWORD" >&2
echo "Authorization: Basic eC1hY2Nlc3MtdG9rZW46Z2hzX3NlY3JldFRva2Vu" >&2
i=0; while [ $i -lt 400 ]; do echo "noise noise noise noise noise noise noise noise $i" >&2; i=$((i+1)); done
echo "pass again: $GHMIRROR_ASKPASS_PASSWORD" >&2
exit 128`)})
	creds := &Credentials{Username: "x-access-token", Password: "ghs_secretToken"}
	_, err := r.Run(context.Background(), Cmd{Args: []string{"fetch"}, Creds: creds})
	var gitErr *Error
	if !errors.As(err, &gitErr) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), creds.Password) || strings.Contains(err.Error(), "eC1hY2Nlc3MtdG9rZW46Z2hzX3NlY3JldFRva2Vu") {
		t.Fatalf("the error leaks the credential:\n%s", err)
	}
	if !strings.Contains(gitErr.Stderr, "pass again: "+redacted) {
		t.Fatalf("stderr tail missing or not redacted:\n%s", gitErr.Stderr)
	}
	if len(gitErr.Stderr) > maxStderr+len(redacted) {
		t.Fatalf("stderr kept %d bytes, cap is %d", len(gitErr.Stderr), maxStderr)
	}
	// Without credentials there is nothing to redact, and nothing breaks.
	if got := redact("plain", nil); got != "plain" {
		t.Fatalf("redact without credentials = %q", got)
	}
	if got := redact("x", &Credentials{}); got != "x" {
		t.Fatalf("redact with an empty password = %q", got)
	}
}

func TestOutputCap(t *testing.T) {
	r := runner(t, Options{GitPath: script(t, `
i=0; while [ $i -lt 20000 ]; do echo "0123456789012345678901234567890123456789"; i=$((i+1)); done
sleep 30`)})
	start := time.Now()
	_, err := r.Run(context.Background(), Cmd{Args: []string{"log"}, MaxStdout: 4096})
	if !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("capped capture: %v", err)
	}
	var out bytes.Buffer
	_, err = r.Run(context.Background(), Cmd{Args: []string{"log"}, Stdout: &out, MaxStdout: 4096})
	if !errors.Is(err, ErrOutputTooLarge) || out.Len() > 4096 {
		t.Fatalf("capped stream: %d bytes, %v", out.Len(), err)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("the child was not killed when it exceeded the cap (%v)", elapsed)
	}
}
