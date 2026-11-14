package gitx

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestAskpassAnswers(t *testing.T) {
	env := map[string]string{
		askpassUserEnv: "x-access-token", askpassPassEnv: "ghs_tok", askpassOriginEnv: "https://GitHub.com",
	}
	getenv := func(k string) string { return env[k] }
	tests := []struct {
		args []string
		out  string
		code int
	}{
		{[]string{"Username for 'https://github.com': "}, "x-access-token\n", 0},
		{[]string{"Password for 'https://x-access-token@github.com': "}, "ghs_tok\n", 0},
		{[]string{"Enter passphrase for key '/root/.ssh/id': "}, "", 1},
		{[]string{"Are you sure you want to continue connecting (yes/no)? "}, "", 1},
		{nil, "", 2},
		{[]string{"Username", "extra"}, "", 2},
		// Only the origin the credentials are for gets an answer.
		{[]string{"Username for 'https://github.com/owner/repo.git': "}, "x-access-token\n", 0},
		{[]string{"Password for 'https://evil.example': "}, "", 1},
		{[]string{"Username for 'https://evil.example': "}, "", 1},
		{[]string{"Password for 'https://x-access-token@github.com:8443': "}, "", 1},
		{[]string{"Password for 'http://x-access-token@github.com': "}, "", 1},
		{[]string{"Password for 'https://github.com.evil.example': "}, "", 1},
		{[]string{"Password for 'https://github.com@evil.example': "}, "", 1},
		{[]string{"Password: "}, "", 1},
		{[]string{"Password for 'not a url': "}, "", 1},
	}
	for _, tt := range tests {
		var out bytes.Buffer
		if code := askpass(tt.args, getenv, &out); code != tt.code || out.String() != tt.out {
			t.Errorf("askpass(%q) = %d, %q; want %d, %q", tt.args, code, out.String(), tt.code, tt.out)
		}
	}
	if code := askpass([]string{"Username for 'https://github.com': "}, getenv, failWriter{}); code != 1 {
		t.Errorf("askpass with a broken stdout = %d", code)
	}
	// No origin configured: fail closed.
	delete(env, askpassOriginEnv)
	var out bytes.Buffer
	if code := askpass([]string{"Password for 'https://github.com': "}, getenv, &out); code != 1 || out.Len() != 0 {
		t.Errorf("askpass without an origin answered: %d, %q", code, out.String())
	}
	for in, want := range map[string]string{
		"https://GitHub.com/a/b.git": "https://github.com", "http://127.0.0.1:8080": "http://127.0.0.1:8080",
		"https://u:p@host:1/x": "https://host:1", "ssh://host/x": "", "/local/path": "", "": "", "https://": "",
	} {
		if got := Origin(in); got != want {
			t.Errorf("Origin(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAskpassMainIsInertWithoutMarker(t *testing.T) {
	if IsAskpass() {
		t.Fatal("the test process believes it is an askpass helper")
	}
	AskpassMain() // must return, not exit
}

// End to end: a child started by the Runner calls $GIT_ASKPASS the way git
// does, which re-executes this test binary, which answers from the
// environment.
func TestAskpassReexec(t *testing.T) {
	r := runner(t, Options{GitPath: script(t, `
u=$("$GIT_ASKPASS" "Username for 'https://example.com': ") || exit 10
p=$("$GIT_ASKPASS" "Password for 'https://$u@example.com': ") || exit 11
"$GIT_ASKPASS" "Something else: " && exit 12
"$GIT_ASKPASS" "Password for 'https://$u@elsewhere.example': " && exit 13
echo "$u:$p"`)})
	creds := &Credentials{
		Username: "x-access-token", Password: "s3cret with spaces & $(dollars) \"quotes\"", Origin: "https://example.com",
	}
	res, err := r.Run(context.Background(), Cmd{Args: []string{"fetch"}, Creds: creds})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(res.Stdout)); got != creds.Username+":"+creds.Password {
		t.Fatalf("askpass answered %q", got)
	}
	// Without credentials the helper is not even offered.
	res, err = r.Run(context.Background(), Cmd{Args: []string{"fetch"}})
	if err == nil {
		t.Fatalf("a child without credentials reached an askpass helper: %q", res.Stdout)
	}
}

func TestIsAuthFailure(t *testing.T) {
	for _, stderr := range []string{
		"fatal: Authentication failed for 'https://github.com/a/b.git/'",
		"fatal: could not read Username for 'https://github.com': terminal prompts disabled",
		"fatal: could not read Password for 'https://x@github.com': No such device or address",
		// The token stopped working after the ref advertisement.
		"error: RPC failed; HTTP 401 curl 22 The requested URL returned error: 401\nfatal: expected flush after ref listing",
	} {
		if !IsAuthFailure(&Error{Command: "fetch", ExitCode: 128, Stderr: stderr}) {
			t.Errorf("not recognised as an auth failure: %s", stderr)
		}
	}
	for _, err := range []error{
		nil,
		errors.New("authentication failed"),
		&Error{Command: "fetch", ExitCode: 128, Stderr: "fatal: repository 'https://x/y' not found"},
		&Error{Command: "fetch", ExitCode: 128, Stderr: "error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403"},
		&Error{Command: "fetch", ExitCode: 128, Stderr: "error: RPC failed; HTTP 500 curl 22 The requested URL returned error: 500"},
		&Error{Command: "fetch", ExitCode: -1, Err: context.Canceled},
	} {
		if IsAuthFailure(err) {
			t.Errorf("wrongly recognised as an auth failure: %v", err)
		}
	}
}

func TestParseVersion(t *testing.T) {
	good := map[string]Version{
		"git version 2.46.0\n":                 {2, 46, 0},
		"git version 2.56.1":                   {2, 56, 1},
		"git version 2.39.5 (Apple Git-154)\n": {2, 39, 5},
		"git version 2.47.0.windows.2":         {2, 47, 0},
		"git version 2.48.0-rc1":               {2, 48, 0},
		"git version 3.0":                      {3, 0, 0},
		"git version 2.46.rc0":                 {2, 46, 0},
	}
	for in, want := range good {
		if got, err := ParseVersion(in); err != nil || got != want {
			t.Errorf("ParseVersion(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "git", "git version", "git version two", "hg version 6.1", "git version 2", "git version x.46.0", "git version 2.y"} {
		if got, err := ParseVersion(in); err == nil {
			t.Errorf("ParseVersion(%q) accepted: %v", in, got)
		}
	}
	if !(Version{2, 45, 9}).Less(MinVersion) || (Version{2, 46, 0}).Less(MinVersion) ||
		!(Version{1, 99, 0}).Less(MinVersion) || (Version{3, 0, 0}).Less(MinVersion) ||
		!(Version{2, 46, 0}).Less(Version{2, 46, 1}) {
		t.Error("version ordering is wrong")
	}
	if got := (Version{2, 46, 1}).String(); got != "2.46.1" {
		t.Errorf("String = %q", got)
	}
}

func TestCheckVersion(t *testing.T) {
	ctx := context.Background()
	// The git on this machine must be new enough for the test suite at all.
	actual := runner(t, Options{})
	if err := actual.CheckVersion(ctx); err != nil {
		t.Fatal(err)
	}
	if p, err := actual.ExecPath(ctx); err != nil || !strings.HasPrefix(p, "/") {
		t.Fatalf("ExecPath = %q, %v", p, err)
	}

	old := runner(t, Options{GitPath: script(t, `echo "git version 2.39.5"`)})
	err := old.CheckVersion(ctx)
	if err == nil || !strings.Contains(err.Error(), "2.39.5") || !strings.Contains(err.Error(), "2.46") {
		t.Fatalf("old git: %v", err)
	}
	odd := runner(t, Options{GitPath: script(t, `echo "something else"`)})
	if err := odd.CheckVersion(ctx); err == nil {
		t.Fatal("accepted unrecognisable version output")
	}
	broken := runner(t, Options{GitPath: script(t, `exit 1`)})
	if err := broken.CheckVersion(ctx); err == nil {
		t.Fatal("accepted a git that cannot report its version")
	}
	if _, err := broken.ExecPath(ctx); err == nil {
		t.Fatal("ExecPath of a broken git succeeded")
	}
}
