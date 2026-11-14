package gitx

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
)

// Environment of an askpass child. Git passes its own environment on to the
// helper, so the credentials travel from ghmirror to git to the re-executed
// ghmirror binary without touching argv, a URL or the filesystem.
const (
	askpassMarkerEnv = "GHMIRROR_ASKPASS"
	askpassUserEnv   = "GHMIRROR_ASKPASS_USERNAME"
	askpassPassEnv   = "GHMIRROR_ASKPASS_PASSWORD"
	askpassOriginEnv = "GHMIRROR_ASKPASS_ORIGIN"
)

// IsAskpass reports whether this process was started by git as the askpass
// helper.
func IsAskpass() bool {
	return os.Getenv(askpassMarkerEnv) == "1"
}

// AskpassMain must be called first thing in main (and in TestMain of test
// binaries that run authenticated git). When the process is an askpass
// helper it answers git's prompt and exits; otherwise it returns at once.
func AskpassMain() {
	if !IsAskpass() {
		return
	}
	os.Exit(askpass(os.Args[1:], os.Getenv, os.Stdout))
}

// askpass answers one prompt. Git calls the helper with a single argument
// such as "Username for 'https://github.com': " or
// "Password for 'https://x-access-token@github.com': ". The quoted URL is
// the server that is asking; the helper answers only when it is the origin
// the credentials were issued for, so a redirect to another host gets
// nothing.
func askpass(args []string, getenv func(string) string, stdout io.Writer) int {
	if len(args) != 1 {
		return 2
	}
	var answer string
	switch {
	case strings.HasPrefix(args[0], "Username"):
		answer = getenv(askpassUserEnv)
	case strings.HasPrefix(args[0], "Password"):
		answer = getenv(askpassPassEnv)
	default:
		return 1
	}
	want := Origin(getenv(askpassOriginEnv))
	if want == "" || promptOrigin(args[0]) != want {
		return 1
	}
	if _, err := fmt.Fprintln(stdout, answer); err != nil {
		return 1
	}
	return 0
}

// promptOrigin extracts the origin from the quoted URL of a git prompt; ""
// when there is none.
func promptOrigin(prompt string) string {
	i, j := strings.IndexByte(prompt, '\''), strings.LastIndexByte(prompt, '\'')
	if i < 0 || j <= i {
		return ""
	}
	return Origin(prompt[i+1 : j])
}

// Origin reduces an http(s) URL to "scheme://host[:port]" in lower case,
// which is what Credentials.Origin holds; "" when rawURL is not such a URL.
func Origin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}
