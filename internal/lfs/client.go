package lfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// MediaType is the content type of the LFS API.
	MediaType = "application/vnd.git-lfs+json"

	maxBatchReply   = 16 << 20
	maxErrorMessage = 200
	batchTimeout    = 2 * time.Minute
	headerTimeout   = time.Minute
	maxRedirects    = 3
)

// The messages of the LFS batch API, as sent and received.
type (
	// BatchRequest asks what to do about a list of objects.
	BatchRequest struct {
		Operation string        `json:"operation"`
		Transfers []string      `json:"transfers,omitempty"`
		Objects   []BatchObject `json:"objects"`
		HashAlgo  string        `json:"hash_algo,omitempty"`
	}
	// BatchResponse answers it, object by object.
	BatchResponse struct {
		Transfer string        `json:"transfer,omitempty"`
		Objects  []BatchObject `json:"objects"`
		HashAlgo string        `json:"hash_algo,omitempty"`
	}
	// BatchObject is an object with either what to do or why not.
	BatchObject struct {
		OID           string            `json:"oid"`
		Size          int64             `json:"size"`
		Authenticated bool              `json:"authenticated,omitempty"`
		Actions       map[string]Action `json:"actions,omitempty"`
		Error         *ObjectError      `json:"error,omitempty"`
	}
	// Action is a request for the client to make.
	Action struct {
		Href   string            `json:"href"`
		Header map[string]string `json:"header,omitempty"`
	}
	// ObjectError is an HTTP-like code and a message for one object.
	ObjectError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
)

// statusError is an answer other than the one asked for.
type statusError struct {
	what       string
	code       int
	message    string
	retryAfter time.Duration
}

func (e *statusError) Error() string {
	text := fmt.Sprintf("%s: HTTP %d", e.what, e.code)
	if e.message != "" {
		text += ": " + e.message
	}
	return text
}

// client talks to upstream's LFS API and to wherever that sends it.
type client struct {
	http  *http.Client
	stall time.Duration
}

func newClient(base *http.Client, stall time.Duration) *client {
	c := &http.Client{}
	if base != nil {
		*c = *base
	} else {
		tr := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck,forcetypeassert // it is one
		tr.ResponseHeaderTimeout = headerTimeout
		c.Transport = tr
	}
	return &client{http: c, stall: stall}
}

// batch asks upstream where to download the objects. The credentials go to
// the remote they are for and nowhere else: a redirect is an error.
func (c *client) batch(ctx context.Context, remote string, creds *gitx.Credentials, objects []state.LFSObject) (map[string]BatchObject, error) {
	ctx, cancel := context.WithTimeout(ctx, batchTimeout)
	defer cancel()
	in := BatchRequest{Operation: "download", Transfers: []string{"basic"}, HashAlgo: "sha256"}
	for _, o := range objects {
		in.Objects = append(in.Objects, BatchObject{OID: o.OID, Size: o.Size})
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, fmt.Errorf("batch request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, remote+"/info/lfs/objects/batch", bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("batch request: the remote URL does not parse")
	}
	req.Header.Set("Accept", MediaType)
	req.Header.Set("Content-Type", MediaType)
	req.Header.Set("User-Agent", "ghmirror")
	if creds != nil {
		req.SetBasicAuth(creds.Username, creds.Password)
	}
	direct := *c.http
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return nil, fmt.Errorf("batch request: %w", withoutURL(err))
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxBatchReply+1))
	if err != nil {
		return nil, fmt.Errorf("batch request: %w", withoutURL(err))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, statusOf("batch request", resp, reply)
	}
	var out BatchResponse
	if len(reply) > maxBatchReply || json.Unmarshal(reply, &out) != nil {
		return nil, errors.New("batch request: the answer is not a batch response")
	}
	if out.Transfer != "" && out.Transfer != "basic" {
		return nil, errors.New("batch request: upstream insists on another transfer than basic")
	}
	byOID := make(map[string]BatchObject, len(out.Objects))
	for _, o := range out.Objects {
		byOID[o.OID] = o
	}
	return byOID, nil
}

// statusOf describes an unexpected answer. The message is upstream's own,
// from the JSON body the API specifies for errors.
func statusOf(what string, resp *http.Response, body []byte) *statusError {
	e := &statusError{what: what, code: resp.StatusCode}
	var reply struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &reply) == nil {
		e.message = shorten(reply.Message)
	}
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
		e.retryAfter = min(time.Duration(secs)*time.Second, maxBackoff)
	}
	return e
}

// shorten makes one bounded line of a text from outside.
func shorten(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if len(s) > maxErrorMessage {
		s = strings.ToValidUTF8(s[:maxErrorMessage], "") + "..."
	}
	return s
}

// withoutURL drops the URL net/http puts into its errors: a download URL is
// signed, so whoever reads it can use it.
func withoutURL(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err
	}
	return err
}

// download requests an object where the batch answer says it is. Only the
// headers of the action are sent, never the credentials, and to the host it
// names only.
func (c *client) download(ctx context.Context, remote string, a Action) (io.ReadCloser, error) {
	from, err := url.Parse(remote)
	if err != nil {
		return nil, errors.New("download: the remote URL does not parse")
	}
	allowed := func(u *url.URL) bool {
		return u.Host != "" && (u.Scheme == "https" || (u.Scheme == "http" && from.Scheme == "http"))
	}
	target, err := url.Parse(a.Href)
	if err != nil || !allowed(target) {
		return nil, errors.New("download: upstream gave no usable URL")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Href, nil)
	if err != nil {
		cancel(nil)
		return nil, errors.New("download: upstream gave no usable URL")
	}
	for k, v := range a.Header {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "ghmirror")
	req.Header.Set("Accept-Encoding", "identity")
	follow := *c.http
	follow.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects || !allowed(next.URL) {
			return errors.New("refused redirect")
		}
		if next.URL.Scheme != target.Scheme || next.URL.Host != target.Host {
			for k := range a.Header {
				next.Header.Del(k)
			}
		}
		return nil
	}
	resp, err := follow.Do(req)
	if err != nil {
		cancel(nil)
		return nil, fmt.Errorf("download: %w", withoutURL(err))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel(nil)
		return nil, statusOf("download", resp, nil)
	}
	b := &stallReader{body: resp.Body, ctx: ctx, cancel: cancel, stall: c.stall}
	b.timer = time.AfterFunc(c.stall, func() { cancel(errStalled) })
	return b, nil
}

var errStalled = errors.New("the transfer stalled")

// stallReader ends a transfer that makes no progress. There is no limit on
// the whole of it: an object may be large and the link slow.
type stallReader struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	stall  time.Duration
	timer  *time.Timer
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.body.Read(p)
	if n > 0 {
		s.timer.Reset(s.stall)
	}
	if err != nil && !errors.Is(err, io.EOF) && errors.Is(context.Cause(s.ctx), errStalled) {
		err = errStalled
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.timer.Stop()
	s.cancel(nil)
	return s.body.Close()
}
