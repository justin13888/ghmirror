package githttp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

const (
	// DefaultBodyStallTimeout is how long one read of a request body may
	// wait for the client before the request is abandoned.
	DefaultBodyStallTimeout = 30 * time.Second
	// DefaultBodyTimeout bounds receiving a whole request body, however
	// steadily it trickles in.
	DefaultBodyTimeout = 5 * time.Minute
	// spoolMemory is how much of a request body is kept in memory before
	// it moves to a temporary file.
	spoolMemory = 256 << 10
)

// errBodyTooLarge is the cause when a request body exceeds its cap.
var errBodyTooLarge = errors.New("githttp: request body exceeds the size cap")

// errBodyTimeout is the cause when the client did not send its request
// body in time.
var errBodyTimeout = errors.New("githttp: timed out receiving the request body")

// spool is a fully received request body: in memory while small, in an
// unlinked-on-close temporary file otherwise.
type spool struct {
	mem  bytes.Buffer
	file *os.File
}

// Reader returns the body from its start.
func (s *spool) Reader() (io.Reader, error) {
	if s.file == nil {
		return bytes.NewReader(s.mem.Bytes()), nil
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind request body: %w", err)
	}
	return s.file, nil
}

// Close removes the temporary file, if there is one.
func (s *spool) Close() {
	if s.file != nil {
		_ = s.file.Close()
		_ = os.Remove(s.file.Name()) //nolint:gosec // G703: the name os.CreateTemp chose
		s.file = nil
	}
}

func (s *spool) write(p []byte, tmpDir string) error {
	if s.file == nil && s.mem.Len()+len(p) <= spoolMemory {
		s.mem.Write(p)
		return nil
	}
	if s.file == nil {
		f, err := os.CreateTemp(tmpDir, "upload-pack-request-*")
		if err != nil {
			return fmt.Errorf("spool request body: %w", err)
		}
		s.file = f
		if _, err := f.Write(s.mem.Bytes()); err != nil {
			return fmt.Errorf("spool request body: %w", err)
		}
		s.mem = bytes.Buffer{}
	}
	if _, err := s.file.Write(p); err != nil {
		return fmt.Errorf("spool request body: %w", err)
	}
	return nil
}

// receive reads the whole request body, as sent, before anything is spent
// on the request: no concurrency slot is held and no git child runs while
// a client is still (or no longer) sending. A stateless-rpc request is
// complete before its response starts, so nothing is lost by waiting.
//
// Each read has stall to make progress and the whole body has total; more
// than limit bytes is errBodyTooLarge.
func (h *Handler) receive(w http.ResponseWriter, r *http.Request, limit int64) (*spool, error) {
	rc := http.NewResponseController(w)
	// The deadlines are best effort where the transport has none (tests
	// with a recorder); a real connection always has them. After a failure
	// the last deadline stays: the server tries to drain what is left of
	// the body before it answers, and must not wait for that either.
	overall := time.Now().Add(h.bodyTimeout)
	s := &spool{}
	buf := make([]byte, 32<<10)
	var total int64
	for {
		deadline := time.Now().Add(h.bodyStall)
		if deadline.After(overall) {
			deadline = overall
		}
		_ = rc.SetReadDeadline(deadline)
		n, err := r.Body.Read(buf)
		total += int64(n)
		if total > limit {
			s.Close()
			return nil, errBodyTooLarge
		}
		if n > 0 {
			if werr := s.write(buf[:n], h.tmpDir); werr != nil {
				s.Close()
				return nil, werr
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, io.EOF):
			_ = rc.SetReadDeadline(time.Time{})
			return s, nil
		case errors.Is(err, os.ErrDeadlineExceeded):
			s.Close()
			return nil, errBodyTimeout
		default:
			s.Close()
			return nil, fmt.Errorf("read request body: %w", err)
		}
	}
}

// cappedReader fails once more than remaining bytes have been read, so a
// small body that inflates hugely does not reach git in full.
type cappedReader struct {
	r         io.Reader
	remaining int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	if c.remaining < 0 {
		return 0, errBodyTooLarge
	}
	return n, err
}
