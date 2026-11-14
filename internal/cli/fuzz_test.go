//go:build unix

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// FuzzMain feeds arbitrary command lines (arguments separated by newlines)
// through dispatch and argument parsing. Whatever the arguments, the binary
// must not panic, must exit 0, 1 or 2, and must keep its output contract: a
// usage error writes nothing to stdout, and every failure is exactly one
// line on stderr.
//
// The environment is an empty data directory and nothing else, so no
// command gets past its own validation: `serve` stops at the missing
// configuration, the read commands at the missing state DB, and
// `app-manifest` at a timeout of a millisecond.
func FuzzMain(f *testing.F) {
	for _, seed := range []string{
		"", "help", "help\nexport", "-h", "--version", "version\nx", "serve\n--x", "nope",
		"refs-at\na/b\n2026-01-01T00:00:00Z", "refs-at\na/b\nyesterday", "refs-at\n--\n-a\n-b",
		"export\na/b\n--at\n2026-01-01T00:00:00+02:00", "export\n--at=x\na/b", "export\n--at", "export\n-at\n\n",
		"export\n--\n--at\nx", "app-manifest\n--org\n-x", "app-manifest\n--listen\n[::1]:0", "app-manifest\n--name\n\xff",
		"app-manifest\n--github-url\nhttps://ghe.example/\n--github-api-url\nhttps://ghe.example/api/v3",
		"export\n" + strings.Repeat("a", 300), "-\n-", "--", "export\n-h",
	} {
		f.Add(seed)
	}
	dir := f.TempDir()
	environ := []string{"GHM_DATA_DIR=" + dir}
	f.Fuzz(func(t *testing.T, line string) {
		var args []string
		if line != "" {
			args = strings.Split(line, "\n")
		}
		if len(args) > 0 && args[0] == "check" {
			t.Skip("check runs git whatever its arguments; its parsing is the same noArgs as serve's")
		}
		var stdout, stderr bytes.Buffer
		a := newApp(append([]string{"ghmirror"}, args...), strings.NewReader(""), &stdout, &stderr, environ)
		a.manifestTimeout = time.Millisecond
		code := a.Run(context.Background())

		errOut := stderr.String()
		oneErrorLine := strings.HasPrefix(errOut, "ghmirror: ") && strings.Count(errOut, "\n") == 1 && strings.HasSuffix(errOut, "\n")
		switch code {
		case ExitOK:
			if errOut != "" {
				t.Fatalf("%q: exit 0 with stderr %q", args, errOut)
			}
		case ExitUsage:
			if stdout.Len() != 0 || !oneErrorLine {
				t.Fatalf("%q: usage error with stdout %q, stderr %q", args, stdout.String(), errOut)
			}
		case ExitFailure:
			if !oneErrorLine {
				t.Fatalf("%q: failure with stderr %q", args, errOut)
			}
		default:
			t.Fatalf("%q: exit code %d", args, code)
		}
		if !strings.Contains(errOut, "\n") && errOut != "" {
			t.Fatalf("%q: unterminated stderr %q", args, errOut)
		}
	})
}
