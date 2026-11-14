package githttp

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
)

// errBodyTooLarge is what the request body reader returns past the cap.
var errBodyTooLarge = errors.New("githttp: request body exceeds the size cap")

// uploadPackArgs builds the one git command this package runs. The
// directory comes from the mirror store (a numeric ID under the data
// directory), never from the request.
func uploadPackArgs(dir string, advertise bool) []string {
	args := []string{"upload-pack", "--stateless-rpc", "--strict"}
	if advertise {
		args = append(args, "--http-backend-info-refs")
	}
	return append(args, "--end-of-options", dir)
}

func protocolEnv(r *http.Request) ([]string, int) {
	env, version := ProtocolEnv(r.Header.Get("Git-Protocol"))
	if env == "" {
		return nil, 0
	}
	return []string{"GIT_PROTOCOL=" + env}, version
}

// infoRefs answers GET info/refs?service=git-upload-pack. The advertisement
// is buffered: it is small next to a pack, and a failure can still become a
// proper error status.
func (h *Handler) infoRefs(w http.ResponseWriter, r *http.Request, repo *mirror.Repo) (int, error) {
	env, version := protocolEnv(r)
	res, err := h.git.Run(r.Context(), gitx.Cmd{
		Dir:       repo.Path(),
		Args:      uploadPackArgs(repo.Path(), true),
		Config:    uploadPackConfig,
		Env:       env,
		Timeout:   advertiseTimeout,
		MaxStdout: maxAdvertisement,
	})
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("advertise refs: %w", err)
	}
	w.Header().Set("Content-Type", contentTypeAdvertisement)
	w.WriteHeader(http.StatusOK)
	if version != 2 {
		// Protocol v0/v1 over smart HTTP starts with the service line and
		// a flush packet; v2 starts with the capability advertisement.
		if _, err := io.WriteString(w, pktLine("# service="+uploadPackService+"\n")+"0000"); err != nil {
			return 0, err
		}
	}
	_, err = w.Write(res.Stdout)
	return 0, err
}

// pktLine frames one line in git's packet format.
func pktLine(s string) string {
	return fmt.Sprintf("%04x%s", len(s)+4, s)
}

// uploadPack answers POST git-upload-pack: the request body is the child's
// stdin, its stdout is streamed back. The child is killed when the client
// goes away (the request context ends) or the timeout passes.
func (h *Handler) uploadPack(w http.ResponseWriter, r *http.Request, repo *mirror.Repo) (int, error) {
	if r.Header.Get("Content-Type") != contentTypeRequest {
		return http.StatusUnsupportedMediaType, errors.New("unexpected content type")
	}
	// The readers below are drained by gitx on another goroutine, which may
	// outlive this call by a moment; the flag is the only state shared.
	var tripped atomic.Bool
	body := &cappedReader{r: r.Body, remaining: h.maxBody, tripped: &tripped}
	var stdin io.Reader = body
	switch r.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(body)
		if err != nil {
			if tripped.Load() {
				return http.StatusRequestEntityTooLarge, errBodyTooLarge
			}
			return http.StatusBadRequest, fmt.Errorf("gzip request body: %w", err)
		}
		stdin = &cappedReader{r: zr, remaining: h.maxBody * maxInflateRatio, tripped: &tripped}
	default:
		return http.StatusUnsupportedMediaType, errors.New("unsupported content encoding")
	}

	env, _ := protocolEnv(r)
	rc := http.NewResponseController(w)
	// Let the response start while the request body is still open. Without
	// this the HTTP/1 server drains the body before the first response
	// byte, which stalls on a client that keeps its side open.
	_ = rc.EnableFullDuplex() // unsupported (HTTP/2, test recorders): not needed there
	out := &streamWriter{w: w, rc: rc}
	_, err := h.git.Run(r.Context(), gitx.Cmd{
		Dir:     repo.Path(),
		Args:    uploadPackArgs(repo.Path(), false),
		Config:  uploadPackConfig,
		Env:     env,
		Stdin:   stdin,
		Stdout:  out,
		Timeout: uploadPackTimeout,
	})
	switch {
	case tripped.Load() && !out.started:
		// Git saw a truncated request; whatever it made of that, the
		// client is told why.
		return http.StatusRequestEntityTooLarge, errBodyTooLarge
	case tripped.Load():
		return 0, errBodyTooLarge
	case err == nil:
		out.start() // an empty response is still a 200 with the result type
		return 0, nil
	case out.started:
		return 0, err // the status is long gone; the client sees a short read
	}
	return http.StatusInternalServerError, err
}

// cappedReader fails once more than remaining bytes have been read, so
// neither a huge body nor a small one that inflates hugely reaches git in
// full.
type cappedReader struct {
	r         io.Reader
	remaining int64
	tripped   *atomic.Bool
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.tripped.Load() {
		return 0, errBodyTooLarge
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	if c.remaining < 0 {
		c.tripped.Store(true)
		return 0, errBodyTooLarge
	}
	return n, err
}

// streamWriter sends the result headers with the first byte and flushes
// after every write, so sideband progress reaches the client as git
// produces it.
type streamWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
}

func (s *streamWriter) start() {
	if !s.started {
		s.started = true
		s.w.Header().Set("Content-Type", contentTypeResult)
		s.w.WriteHeader(http.StatusOK)
	}
}

func (s *streamWriter) Write(p []byte) (int, error) {
	s.start()
	// A rolling deadline: a client that stops reading fails this write
	// instead of holding a concurrency slot for as long as it likes.
	_ = s.rc.SetWriteDeadline(time.Now().Add(writeStallTimeout))
	n, err := s.w.Write(p)
	if err == nil {
		_ = s.rc.Flush() // not every ResponseWriter can; the data is still sent
	}
	return n, err
}
