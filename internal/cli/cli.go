//go:build unix

// Package cli is the command line of the ghmirror binary: subcommand
// dispatch and the wiring of `serve` (docs/spec/09-cli.md).
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/version"
)

// Exit codes of the binary.
const (
	// ExitOK: the command did what it was asked.
	ExitOK = 0
	// ExitFailure: the command was understood and failed.
	ExitFailure = 1
	// ExitUsage: the command line itself was wrong; nothing was attempted.
	ExitUsage = 2
)

// program is the name used in usage and error lines.
const program = "ghmirror"

// App is one invocation of the binary with everything it touches injected.
// The unexported fields are the seams tests replace.
type App struct {
	args    []string
	stdin   io.Reader
	stdout  io.Writer
	stderr  io.Writer
	environ []string

	// readFile reads the configuration file.
	readFile func(string) ([]byte, error)
	// wireServe and wireChecks add what lives outside this package's own
	// dependencies; see wire.go.
	wireServe  func(context.Context, *Components) error
	wireChecks func() []Check
	// isTerminal guards `export` against writing a bundle to a terminal.
	isTerminal func(io.Writer) bool
	// shutdownTimeout bounds the graceful shutdown of `serve`.
	shutdownTimeout time.Duration
	// after is time.After; every wait of `serve` goes through it.
	after func(time.Duration) <-chan time.Time
	// lockWait, lockPoll and lockRetry time the writer lock: how long
	// `serve` waits for it at startup, how often it tries meanwhile, and
	// how often a read-only process looks again.
	lockWait, lockPoll, lockRetry time.Duration
	// setupTracing builds the tracer provider; traceTimeout bounds its
	// final flush.
	setupTracing func(context.Context, string) (*obs.Tracing, error)
	traceTimeout time.Duration
	// beforeRecovery, when set, runs just before startup recovery.
	beforeRecovery func(*Components)
	// manifestTimeout bounds the wait for the browser in `app-manifest`.
	manifestTimeout time.Duration
	// httpClient talks to GitHub in `app-manifest`.
	httpClient *http.Client
}

// Main runs the command named by args (args[0] is the program name) and
// returns the process exit code. It installs the SIGINT/SIGTERM handler: the
// first signal asks the command to stop gracefully, a second one kills the
// process the default way.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer, environ []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	return newApp(args, stdin, stdout, stderr, environ).Run(ctx)
}

func newApp(args []string, stdin io.Reader, stdout, stderr io.Writer, environ []string) *App {
	return &App{
		args: args, stdin: stdin, stdout: stdout, stderr: stderr, environ: environ,
		readFile:        os.ReadFile,
		wireServe:       wireServe,
		wireChecks:      wireChecks,
		isTerminal:      isTerminal,
		shutdownTimeout: defaultShutdownTimeout,
		after:           time.After,
		lockWait:        defaultLockWait,
		lockPoll:        defaultLockPoll,
		lockRetry:       defaultLockRetry,
		setupTracing:    obs.SetupTracing,
		traceTimeout:    defaultTraceTimeout,
		manifestTimeout: defaultManifestTimeout,
		httpClient:      &http.Client{Timeout: 30 * time.Second},
	}
}

// command is one subcommand.
type command struct {
	name    string
	args    string // the argument synopsis, after the name
	summary string
	run     func(a *App, ctx context.Context, args []string) error
}

// commands is the whole command line, in the order `help` lists it.
func commands() []command {
	return []command{
		{"serve", "", "mirror and serve (the default)", (*App).serve},
		{"check", "", "validate configuration, data directory and git; report", (*App).check},
		{"refs-at", "<repo> <RFC3339>", "print the ref map of a repository as it was at a time", (*App).refsAt},
		{"export", "<repo> --at <RFC3339>", "write a git bundle of that ref map to stdout", (*App).export},
		{"app-manifest", "[--org <name>] [--name <app>] [--out <dir>] [--public] [--issues] [--pulls] [--listen <addr>] [--allow-non-loopback] [--callback-url <url>] [--github-url <url>] [--github-api-url <url>]",
			"create the GitHub App; writes its ID and private key", (*App).appManifest},
		{"version", "", "print the version", (*App).version},
	}
}

func lookup(name string) (command, bool) {
	for _, c := range commands() {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// usageError is a mistake on the command line: exit code 2.
type usageError struct {
	cmd string
	msg string
}

func (e *usageError) Error() string { return e.msg }

func usagef(cmd, format string, args ...any) error {
	return &usageError{cmd: cmd, msg: fmt.Sprintf(format, args...)}
}

// errReported marks a failure the command already reported (as a log record
// or in its own output); Run adds nothing and exits 1.
var errReported = errors.New("already reported")

// errHelp asks for the command's usage on stdout: exit code 0.
type errHelp struct{ cmd command }

func (errHelp) Error() string { return "help requested" }

// Run dispatches and maps the outcome to an exit code. Errors are one line
// on stderr.
func (a *App) Run(ctx context.Context) int {
	var rest []string
	if len(a.args) > 1 {
		rest = a.args[1:]
	}
	name := "serve"
	if len(rest) > 0 {
		name, rest = rest[0], rest[1:]
	}
	switch name {
	case "help", "-h", "-help", "--help":
		return a.help(rest)
	case "-version", "--version":
		name = "version"
	}
	cmd, ok := lookup(name)
	if !ok {
		kind := "command"
		if strings.HasPrefix(name, "-") {
			kind = "flag"
		}
		a.errorLine(fmt.Sprintf("unknown %s %q (run '%s help')", kind, printable(name), program))
		return ExitUsage
	}
	err := cmd.run(a, ctx, rest)
	var help errHelp
	var usage *usageError
	switch {
	case err == nil:
		return ExitOK
	case errors.As(err, &help):
		a.commandUsage(a.stdout, help.cmd)
		return ExitOK
	case errors.As(err, &usage):
		a.errorLine(fmt.Sprintf("%s: %s (run '%s help %s')", cmd.name, usage.msg, program, cmd.name))
		return ExitUsage
	case errors.Is(err, errReported):
		return ExitFailure
	}
	a.errorLine(fmt.Sprintf("%s: %s", cmd.name, err))
	return ExitFailure
}

// errorLine writes one line to stderr, whatever the message contains.
func (a *App) errorLine(msg string) {
	msg = strings.Join(strings.FieldsFunc(msg, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
	_, _ = fmt.Fprintf(a.stderr, "%s: %s\n", program, msg)
}

// printable keeps an argument echoed in an error line short and on one line.
func printable(s string) string {
	const limit = 80
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strings.ToValidUTF8(s, "?")
}

func (a *App) help(args []string) int {
	if len(args) == 0 {
		a.usage(a.stdout)
		return ExitOK
	}
	cmd, ok := lookup(args[0])
	if !ok || len(args) > 1 {
		a.errorLine(fmt.Sprintf("help: unknown command %q (run '%s help')", printable(strings.Join(args, " ")), program))
		return ExitUsage
	}
	a.commandUsage(a.stdout, cmd)
	return ExitOK
}

func (a *App) usage(w io.Writer) {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: read-only GitHub mirror\n\nUsage: %s [command]\n\nCommands:\n", program, program)
	for _, c := range commands() {
		fmt.Fprintf(&b, "  %-13s %s\n", c.name, c.summary)
	}
	fmt.Fprintf(&b, "  %-13s %s\n", "help [cmd]", "show this text, or the usage of one command")
	b.WriteString("\nConfiguration is read from GHM_* environment variables; see README.md.\n" +
		"Exit codes: 0 success, 1 failure, 2 usage error.\n")
	_, _ = io.WriteString(w, b.String())
}

func (a *App) commandUsage(w io.Writer, c command) {
	line := "Usage: " + program + " " + c.name
	if c.args != "" {
		line += " " + c.args
	}
	_, _ = fmt.Fprintf(w, "%s\n\n  %s\n", line, c.summary)
}

func (a *App) version(_ context.Context, args []string) error {
	fs := a.flagSet("version")
	if err := a.noArgs(fs, args); err != nil {
		return err
	}
	_, err := fmt.Fprintf(a.stdout, "%s %s\n", program, version.String())
	return err
}

// flagSet returns a FlagSet that reports nothing itself: Run prints errors.
func (a *App) flagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parse parses flags and positional arguments in any order ("export
// owner/repo --at T" and "export --at T owner/repo" are the same). After a
// bare "--" everything is positional.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			cmd, _ := lookup(fs.Name())
			if errors.Is(err, flag.ErrHelp) {
				return nil, errHelp{cmd: cmd}
			}
			return nil, usagef(fs.Name(), "%s", printable(err.Error()))
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(positional, rest...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// noArgs parses a command line that takes no positional arguments.
func (a *App) noArgs(fs *flag.FlagSet, args []string) error {
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return usagef(fs.Name(), "unexpected argument %q", printable(positional[0]))
	}
	return nil
}

// parseTime reads the RFC 3339 instant the snapshot commands take.
func parseTime(cmd, what, value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, usagef(cmd, "%s %q is not an RFC 3339 time (example: 2026-01-31T12:00:00Z)", what, printable(value))
	}
	return t, nil
}
