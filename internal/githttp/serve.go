package githttp

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
)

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
func (h *Handler) infoRefs(w http.ResponseWriter, r *http.Request, repo *mirror.Repo, _ *spool) (int, error) {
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

// checkRequest validates the headers of an upload-pack POST.
func checkRequest(r *http.Request) (gzipped bool, status int, err error) {
	if r.Header.Get("Content-Type") != contentTypeRequest {
		return false, http.StatusUnsupportedMediaType, errors.New("unexpected content type")
	}
	switch r.Header.Get("Content-Encoding") {
	case "", "identity":
		return false, 0, nil
	case "gzip", "x-gzip":
		return true, 0, nil
	}
	return false, http.StatusUnsupportedMediaType, errors.New("unsupported content encoding")
}

// prepare receives and vets the request body of an upload-pack POST. It
// runs before a concurrency slot is taken: a client that sends slowly, or
// not at all, costs a connection and nothing else.
func (h *Handler) prepare(w http.ResponseWriter, r *http.Request) (*spool, int, error) {
	gzipped, status, err := checkRequest(r)
	if err != nil {
		return nil, status, err
	}
	body, err := h.receive(w, r, h.maxBody)
	switch {
	case errors.Is(err, errBodyTooLarge):
		return nil, http.StatusRequestEntityTooLarge, err
	case errors.Is(err, errBodyTimeout):
		return nil, http.StatusRequestTimeout, err
	case err != nil:
		return nil, http.StatusBadRequest, err
	}
	if gzipped {
		// Inflate once to nowhere: a corrupt or exploding body is refused
		// here, not discovered by git halfway through.
		in, err := h.stdin(body, true)
		if err == nil {
			_, err = io.Copy(io.Discard, in)
		}
		if err != nil {
			body.Close()
			if errors.Is(err, errBodyTooLarge) {
				return nil, http.StatusRequestEntityTooLarge, err
			}
			return nil, http.StatusBadRequest, fmt.Errorf("gzip request body: %w", err)
		}
	}
	return body, 0, nil
}

// stdin is the received body as git reads it: inflated when it was sent
// compressed, with the inflated size capped.
func (h *Handler) stdin(body *spool, gzipped bool) (io.Reader, error) {
	in, err := body.Reader()
	if err != nil || !gzipped {
		return in, err
	}
	zr, err := gzip.NewReader(in)
	if err != nil {
		return nil, err
	}
	return &cappedReader{r: zr, remaining: h.maxBody * maxInflateRatio}, nil
}

// uploadPack answers POST git-upload-pack: the received body is the
// child's stdin, its stdout is streamed back. The child is killed when the
// client goes away (the request context ends) or the timeout passes.
func (h *Handler) uploadPack(w http.ResponseWriter, r *http.Request, repo *mirror.Repo, body *spool) (int, error) {
	gzipped, _, _ := checkRequest(r)
	stdin, err := h.stdin(body, gzipped)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	env, _ := protocolEnv(r)
	out := &streamWriter{w: w, rc: http.NewResponseController(w)}
	_, err = h.git.Run(r.Context(), gitx.Cmd{
		Dir:     repo.Path(),
		Args:    uploadPackArgs(repo.Path(), false),
		Config:  uploadPackConfig,
		Env:     env,
		Stdin:   stdin,
		Stdout:  out,
		Timeout: uploadPackTimeout,
	})
	switch {
	case err == nil:
		out.start() // an empty response is still a 200 with the result type
		return 0, nil
	case out.started:
		return 0, err // the status is long gone; the client sees a short read
	}
	return http.StatusInternalServerError, err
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
