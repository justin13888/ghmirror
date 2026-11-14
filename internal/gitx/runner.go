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
	"syscall"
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
	// WaitDelay is how long to wait for output pipes after a kill.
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

// Credentials answer git's username and password prompts.
type Credentials struct {
	Username string
	Password string
}

// Cmd is one git invocation. Args[0] is the git subcommand.
type Cmd struct {
	// Dir is the working directory, normally the bare repository.
	Dir  string
	Args []string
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

// baseEnv is the complete environment of a child before per-call additions.
// Nothing is inherited from the parent except the value of PATH.
func baseEnv(home, tmp string) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = defaultPath
	}
	return []string{
		"PATH=" + path,
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"LANG=C",
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=ghmirror",
		"GIT_AUTHOR_EMAIL=ghmirror@localhost",
		"GIT_COMMITTER_NAME=ghmirror",
		"GIT_COMMITTER_EMAIL=ghmirror@localhost",
	}
}

// Environ returns the environment a child would get for the given call. The
// credential values are included, so the result must never be logged.
func (r *Runner) Environ(c Cmd) []string {
	env := make([]string, 0, len(r.baseEnv)+len(c.Env)+4)
	env = append(env, r.baseEnv...)
	env = append(env, c.Env...)
	if c.Creds != nil {
		env = append(env,
			"GIT_ASKPASS="+r.askpass,
			askpassMarkerEnv+"=1",
			askpassUserEnv+"="+c.Creds.Username,
			askpassPassEnv+"="+c.Creds.Password,
		)
	}
	return env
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = r.waitDelay
	cmd.Cancel = func() error {
		// Negative PID: the whole process group, so helpers such as
		// git-remote-https and index-pack die with their parent.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}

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

// startAndWait runs cmd with stdin fed from an OS pipe we own. os/exec would
// otherwise wait for its own copy from stdin to finish, and a reader that
// never returns (a stalled HTTP body, say) would keep Wait blocked long
// after the child was killed. Here the child's exit closes the pipe; the
// copying goroutine ends as soon as the caller's reader lets go.
func startAndWait(cmd *exec.Cmd, stdin io.Reader) error {
	if stdin == nil {
		return cmd.Run()
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create stdin pipe: %w", err)
	}
	cmd.Stdin = pr
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return err
	}
	_ = pr.Close() // the child holds its own copy
	go func() {
		_, _ = io.Copy(pw, stdin) // ends with EPIPE or ErrClosed once the child is gone
		_ = pw.Close()
	}()
	err = cmd.Wait()
	_ = pw.Close()
	return err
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
