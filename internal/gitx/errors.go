package gitx

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
)

// maxStderr is how much of a child's stderr an Error keeps (the tail).
const maxStderr = 8 << 10

// ErrOutputTooLarge is the cause of an Error when stdout exceeded its cap.
var ErrOutputTooLarge = errors.New("git output exceeded the size cap")

// Error describes a failed git command. It never contains arguments.
type Error struct {
	// Command is the git subcommand.
	Command string
	// ExitCode is -1 when the child did not exit on its own.
	ExitCode int
	// Stderr is the bounded, redacted tail of the child's stderr.
	Stderr string
	// Err is the underlying cause: a context error, ErrOutputTooLarge or
	// the error from os/exec.
	Err error
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("git %s: %v", e.Command, e.Err)
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += ": " + s
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// ExitCode returns the exit code carried by err: 0 for nil, -1 when err is
// not a git exit.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var e *Error
	if errors.As(err, &e) {
		return e.ExitCode
	}
	return -1
}

// IsAuthFailure reports whether git failed because the remote rejected or
// demanded credentials, which callers answer by refreshing the token once.
//
// A token can also stop working between two requests of one git command
// (it expired or was revoked after the ref advertisement was served). Git
// does not ask for credentials again then; the POST fails with "RPC failed;
// HTTP 401 ... The requested URL returned error: 401".
func IsAuthFailure(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	s := strings.ToLower(e.Stderr)
	return strings.Contains(s, "authentication failed") ||
		strings.Contains(s, "returned error: 401") ||
		strings.Contains(s, "could not read username") ||
		strings.Contains(s, "could not read password") ||
		strings.Contains(s, "terminal prompts disabled")
}

const redacted = "[REDACTED]"

// redact removes the credential, and its HTTP Basic encodings, from text
// that is about to leave the package. Git does not print credentials with
// the environment gitx gives it; this is defence in depth.
func redact(s string, creds *Credentials) string {
	if creds == nil || creds.Password == "" || s == "" {
		return s
	}
	s = strings.ReplaceAll(s, creds.Password, redacted)
	pair := []byte(creds.Username + ":" + creds.Password)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding} {
		s = strings.ReplaceAll(s, enc.EncodeToString(pair), redacted)
	}
	return s
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// limitWriter forwards to w until more than the cap has been written, then
// calls onExceed (which kills the child) and fails every later write.
type limitWriter struct {
	w         io.Writer
	remaining int64
	limited   bool
	exceeded  atomic.Bool
	onExceed  func()
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.exceeded.Load() {
		return 0, ErrOutputTooLarge
	}
	if l.limited && int64(len(p)) > l.remaining {
		l.exceeded.Store(true)
		l.onExceed()
		return 0, ErrOutputTooLarge
	}
	n, err := l.w.Write(p)
	l.remaining -= int64(n)
	return n, err
}
