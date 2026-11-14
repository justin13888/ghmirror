package gitx

import (
	"fmt"
	"io"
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
// "Password for 'https://x-access-token@github.com': ".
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
	if _, err := fmt.Fprintln(stdout, answer); err != nil {
		return 1
	}
	return 0
}
