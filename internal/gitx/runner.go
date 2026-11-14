// Package gitx is the only place ghmirror starts git. Every child gets an
// allowlisted environment, its own process group, a timeout, bounded output
// and, when credentials are needed, an askpass helper instead of a token in
// argv, a URL or a file.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/justin13888/ghmirror/internal/obs"
)

const (
	// DefaultTimeout bounds a git command that sets no timeout of its own.
	DefaultTimeout = 10 * time.Minute
	// DefaultMaxStdout caps stdout captured in memory.
	DefaultMaxStdout = 64 << 20
	defaultWaitDelay = 5 * time.Second
	defaultPath      = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// Options configures a Runner. Home and TmpDir are required.
type Options struct {
	// GitPath is the git executable; resolved from PATH when empty.
	GitPath string
	// Home becomes HOME of every child (<data>/.ghmirror/home).
	Home string
	// TmpDir becomes TMPDIR of every child (<data>/.ghmirror/tmp).
	TmpDir string
	// Askpass is the program git runs for credentials; the running binary
	// when empty. It must call AskpassMain early in main.
	Askpass string
	// ExtraEnv is appended to the allowlisted environment of every child,
	// for deployment needs such as HTTPS_PROXY. Never put secrets here.
	ExtraEnv []string
	// WaitDelay is how long a cancelled child gets to exit after SIGTERM
	// (so git can remove its lock files) before its process group is
	// killed with SIGKILL.
	WaitDelay time.Duration
	Logger    *slog.Logger
	Metrics   *obs.Metrics
	Tracer    trace.Tracer
}

// Runner starts git children.
type Runner struct {
	git       string
	askpass   string
	baseEnv   []string
	waitDelay time.Duration
	log       *slog.Logger
	metrics   *obs.Metrics
	tracer    trace.Tracer
}

// Credentials answer git's username and password prompts, for one origin
// only.
type Credentials struct {
	Username string
	Password string
	// Origin is the scheme and host the credentials are for, for example
	// "https://github.com". The askpass helper refuses a prompt that names
	// any other origin (a redirect, say), and refuses every prompt when
	// Origin is empty.
	Origin string
}

// Cmd is one git invocation. Args[0] is the git subcommand.
type Cmd struct {
	// Dir is the bare repository the command works on. It becomes the
	// working directory and GIT_DIR, so git never goes looking for a
	// repository: if Dir is not one, the command fails instead of finding
	// an enclosing repository and operating on that.
	Dir  string
	Args []string
	// Config adds "key=value" settings for this call only, as `git -c`
	// would, without putting them in argv.
	Config []string
	// Stdin is fed to the child when set.
	Stdin io.Reader
	// Stdout receives the child's stdout. When nil, stdout is captured into
	// Result.Stdout, capped at MaxStdout (DefaultMaxStdout when zero).
	Stdout io.Writer
	// MaxStdout kills the child once it has written more bytes than this.
	// Zero means DefaultMaxStdout when capturing and no cap when streaming.
	MaxStdout int64
	// Timeout overrides DefaultTimeout.
	Timeout time.Duration
	// Env adds variables for this call only (for example commit dates).
	Env []string
	// Creds makes the askpass helper available to this child.
	Creds *Credentials
}

// Result is the outcome of a successful command.
type Result struct {
	// Stdout is the captured output; nil when Cmd.Stdout was set.
	Stdout []byte
}

// New validates the options and returns a Runner.
func New(opts Options) (*Runner, error) {
	if opts.Home == "" || opts.TmpDir == "" {
		return nil, errors.New("gitx: Home and TmpDir are required")
	}
	git := opts.GitPath
	if git == "" {
		p, err := exec.LookPath("git")
		if err != nil {
			return nil, fmt.Errorf("gitx: git not found in PATH: %w", err)
		}
		git = p
	}
	askpass := opts.Askpass
	if askpass == "" {
		p, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("gitx: locate own executable for askpass: %w", err)
		}
		askpass = p
	}
	r := &Runner{
		git:       git,
		askpass:   askpass,
		waitDelay: opts.WaitDelay,
		log:       opts.Logger,
		metrics:   opts.Metrics,
		tracer:    opts.Tracer,
	}
	if r.waitDelay <= 0 {
		r.waitDelay = defaultWaitDelay
	}
	if r.log == nil {
		r.log = obs.Discard()
	}
	if r.tracer == nil {
		r.tracer = noop.NewTracerProvider().Tracer(obs.TracerName)
	}
	r.baseEnv = append(baseEnv(opts.Home, opts.TmpDir), opts.ExtraEnv...)
	return r, nil
}

// Run executes one git command and waits for it. On failure the error is an
// *Error carrying the exit code and a bounded, redacted copy of stderr.
func (r *Runner) Run(ctx context.Context, c Cmd) (Result, error) {
	name := commandName(c.Args)
	ctx, span := r.tracer.Start(ctx, "git "+name, trace.WithAttributes(attribute.String("git.command", name)))
	defer span.End()

	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	res, err := r.run(runCtx, cancel, name, c)
	elapsed := time.Since(start)

	outcome := "ok"
	switch {
	case err != nil && runCtx.Err() != nil:
		outcome = "canceled"
	case err != nil:
		outcome = "error"
	}
	if r.metrics != nil {
		r.metrics.GitCommandDuration.WithLabelValues(name, outcome).Observe(elapsed.Seconds())
	}
	span.SetAttributes(attribute.Int("git.exit_code", ExitCode(err)))
	if err != nil {
		// The description is fixed text: stderr never reaches a span.
		span.SetStatus(codes.Error, "git "+name+" failed")
	}
	r.log.DebugContext(ctx, "git command", "command", name, "outcome", outcome,
		"exit_code", ExitCode(err), "duration_ms", elapsed.Milliseconds())
	return res, err
}

func (r *Runner) run(ctx context.Context, cancel context.CancelFunc, name string, c Cmd) (Result, error) {
	if len(c.Args) == 0 {
		return Result{}, &Error{Command: name, ExitCode: -1, Err: errors.New("no arguments")}
	}
	cmd := exec.CommandContext(ctx, r.git, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = r.Environ(c)
	stop := r.killOnCancel(cmd)
	defer stop()

	var captured *bytes.Buffer
	limit := c.MaxStdout
	out := c.Stdout
	if out == nil {
		captured = &bytes.Buffer{}
		out = captured
		if limit <= 0 {
			limit = DefaultMaxStdout
		}
	}
	lw := &limitWriter{w: out, remaining: limit, limited: limit > 0, onExceed: cancel}
	cmd.Stdout = lw
	stderr := &tailBuffer{max: maxStderr}
	cmd.Stderr = stderr

	runErr := startAndWait(cmd, c.Stdin)
	if runErr == nil {
		if captured != nil {
			return Result{Stdout: captured.Bytes()}, nil
		}
		return Result{}, nil
	}

	e := &Error{Command: name, ExitCode: -1, Stderr: redact(stderr.String(), c.Creds), Err: runErr}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		e.ExitCode = exitErr.ExitCode()
	}
	switch {
	case lw.exceeded.Load():
		e.Err = ErrOutputTooLarge
	case ctx.Err() != nil:
		e.Err = ctx.Err()
	}
	return Result{}, e
}

// commandName returns the git subcommand for metrics and spans. Arguments
// are never reported: they may carry repository names or URLs.
func commandName(args []string) string {
	if len(args) == 0 || args[0] == "" || args[0][0] == '-' {
		return "git"
	}
	for _, r := range args[0] {
		if (r < 'a' || r > 'z') && r != '-' {
			return "git"
		}
	}
	return args[0]
}
