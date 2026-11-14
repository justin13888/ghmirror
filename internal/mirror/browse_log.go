package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

const (
	// MaxLogPage is the most commits one Log call returns.
	MaxLogPage = 100
	// maxLogSkip bounds how deep into history a page may start.
	maxLogSkip = 1_000_000
	// maxCommitSize caps a commit object read for display.
	maxCommitSize = 1 << 20
	// defaultDiffBytes and defaultDiffTimeout apply when Diff is called
	// without caps.
	defaultDiffBytes   = 1 << 20
	defaultDiffTimeout = 10 * time.Second
	// logFields is the number of lines per commit in logFormat.
	logFields = 10
)

// logFormat prints one field per line. No field can contain a newline: the
// idents are single header lines and %s is the subject folded to one line.
const logFormat = "--format=%H%n%T%n%P%n%an%n%ae%n%at%n%cn%n%ce%n%ct%n%s"

// Commit is one commit of the mirrored history.
type Commit struct {
	OID     string
	Tree    string
	Parents []string

	AuthorName     string
	AuthorEmail    string
	AuthorTime     time.Time
	CommitterName  string
	CommitterEmail string
	CommitTime     time.Time

	// Subject is the first paragraph of the message on one line.
	Subject string
	// Body is the message after the subject; Log leaves it empty.
	Body string
}

func unixTime(s string) time.Time {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

// Log returns one page of the history of a commit, newest first: at most
// limit commits (clamped to 1..MaxLogPage) after skipping skip. Git is
// always given both bounds, so it never walks the whole history.
func (r *Repo) Log(ctx context.Context, commit string, skip, limit int) ([]Commit, error) {
	if !validSHA(commit) {
		return nil, ErrInvalid
	}
	start, err := r.peelCommit(ctx, commit)
	if err != nil {
		return nil, err
	}
	limit = min(max(limit, 1), MaxLogPage)
	skip = min(max(skip, 0), maxLogSkip)
	out, err := r.browse(ctx, nil, "log", logFormat, "-n", strconv.Itoa(limit), "--skip="+strconv.Itoa(skip),
		"--end-of-options", start)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: log: %w", r.id, err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines)%logFields != 0 {
		return nil, fmt.Errorf("mirror: repository %d: log: unexpected output", r.id)
	}
	commits := make([]Commit, 0, len(lines)/logFields)
	for i := 0; i < len(lines); i += logFields {
		f := lines[i : i+logFields]
		commits = append(commits, Commit{
			OID: f[0], Tree: f[1], Parents: strings.Fields(f[2]),
			AuthorName: f[3], AuthorEmail: f[4], AuthorTime: unixTime(f[5]),
			CommitterName: f[6], CommitterEmail: f[7], CommitTime: unixTime(f[8]),
			Subject: f[9],
		})
	}
	return commits, nil
}

// Commit reads one commit with its whole message. The object ID may also be
// that of a tag, which is peeled.
func (r *Repo) Commit(ctx context.Context, oid string) (Commit, error) {
	if !validSHA(oid) {
		return Commit{}, ErrInvalid
	}
	oid, err := r.peelCommit(ctx, oid)
	if err != nil {
		return Commit{}, err
	}
	res, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir:       r.dir,
		Args:      []string{"cat-file", "--end-of-options", "commit", oid},
		Timeout:   browseTimeout,
		MaxStdout: maxCommitSize,
	})
	if errors.Is(err, gitx.ErrOutputTooLarge) {
		return Commit{}, ErrTooLarge
	}
	if err != nil {
		return Commit{}, fmt.Errorf("mirror: repository %d: read commit: %w", r.id, err)
	}
	c := parseCommit(res.Stdout)
	c.OID = oid
	return c, nil
}

// parseCommit reads a raw commit object. It never fails: a header it does
// not understand is skipped and a malformed ident yields what can be read.
func parseCommit(raw []byte) Commit {
	var c Commit
	header, message, _ := bytes.Cut(raw, []byte("\n\n"))
	for line := range strings.SplitSeq(string(header), "\n") {
		if strings.HasPrefix(line, " ") {
			continue // continuation of a multi-line header such as gpgsig
		}
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tree":
			c.Tree = value
		case "parent":
			c.Parents = append(c.Parents, value)
		case "author":
			c.AuthorName, c.AuthorEmail, c.AuthorTime = parseIdent(value)
		case "committer":
			c.CommitterName, c.CommitterEmail, c.CommitTime = parseIdent(value)
		}
	}
	msg := strings.TrimLeft(string(message), "\n")
	subject, body, _ := strings.Cut(msg, "\n\n")
	c.Subject = strings.Join(strings.Fields(strings.ReplaceAll(subject, "\n", " ")), " ")
	c.Body = strings.TrimRight(strings.TrimLeft(body, "\n"), "\n")
	return c
}

// parseIdent splits "Name <email> <unix> <tz>".
func parseIdent(s string) (name, email string, when time.Time) {
	open, closing := strings.IndexByte(s, '<'), strings.LastIndexByte(s, '>')
	if open < 0 || closing < open {
		return strings.TrimSpace(s), "", time.Time{}
	}
	name = strings.TrimSpace(s[:open])
	email = s[open+1 : closing]
	if f := strings.Fields(s[closing+1:]); len(f) > 0 {
		when = unixTime(f[0])
	}
	return name, email, when
}

// Diff is the patch a commit introduced.
type Diff struct {
	// Patch is unified diff text, cut at a line boundary when Truncated.
	Patch []byte
	// Truncated is true when the size or time cap stopped git.
	Truncated bool
}

// capWriter keeps the first limit bytes written to it and, at the first
// byte beyond that, cancels the command producing them.
type capWriter struct {
	mu        sync.Mutex
	buf       []byte
	limit     int64
	truncated bool
	cancel    context.CancelFunc
}

func (w *capWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.truncated {
		return len(p), nil
	}
	if room := w.limit - int64(len(w.buf)); int64(len(p)) > room {
		w.buf = append(w.buf, p[:room]...)
		w.truncated = true
		w.cancel()
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

// Diff returns the patch of a commit against its first parent (a root
// commit against the empty tree). It is capped at maxBytes and timeout
// (defaults apply when either is not positive): when a cap trips, what git
// had produced is returned up to the last complete line, with Truncated
// set. Cancellation of the caller's own context is an error.
func (r *Repo) Diff(ctx context.Context, oid string, maxBytes int64, timeout time.Duration) (Diff, error) {
	if !validSHA(oid) {
		return Diff{}, ErrInvalid
	}
	oid, err := r.peelCommit(ctx, oid)
	if err != nil {
		return Diff{}, err
	}
	if maxBytes <= 0 {
		maxBytes = defaultDiffBytes
	}
	if timeout <= 0 {
		timeout = defaultDiffTimeout
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &capWriter{limit: maxBytes, cancel: cancel}
	_, err = r.store.git.Run(runCtx, gitx.Cmd{
		Dir: r.dir,
		Args: []string{
			"diff-tree", "-p", "-M", "--no-color", "--no-ext-diff", "--no-textconv", "--no-commit-id",
			"--root", "--diff-merges=first-parent", "--end-of-options", oid,
		},
		Stdout:  w,
		Timeout: timeout,
		Env:     literalPathspecs,
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		return Diff{Patch: w.buf}, nil
	}
	if ctx.Err() != nil {
		return Diff{}, fmt.Errorf("mirror: repository %d: diff: %w", r.id, ctx.Err())
	}
	if !w.truncated && !errors.Is(err, context.DeadlineExceeded) {
		return Diff{}, fmt.Errorf("mirror: repository %d: diff: %w", r.id, err)
	}
	patch := w.buf[:bytes.LastIndexByte(w.buf, '\n')+1]
	return Diff{Patch: patch, Truncated: true}, nil
}
