package fakegithub

import "net/http"

// Endpoint templates, as the client labels them.
const (
	App           = "/app"
	Installations = "/app/installations"
	AccessTokens  = "/app/installations/{id}/access_tokens" //nolint:gosec // G101: an endpoint template, not a credential
	Repositories  = "/installation/repositories"
)

// Fault makes matching requests misbehave.
type Fault struct {
	// Endpoint is one of the templates above; empty matches all.
	Endpoint string
	// Page restricts the fault to one page of a listing; 0 matches all.
	Page int
	// Installation restricts the fault to requests about one installation
	// (its token request, or a listing made with its token); 0 matches all.
	Installation int64
	// Times is how many requests the fault applies to: 0 means once, a
	// negative number means until ClearFaults.
	Times int

	// Status, when set, is answered instead of the real response, with
	// Header.
	Status int
	Header map[string]string
	// Message is the "message" of the Status answer's body; a generic one
	// when empty.
	Message string
	// Hang holds the request until the client gives up (a timeout).
	Hang bool
	// Drop closes the connection in the middle of the response body.
	Drop bool
	// TotalCountDelta is added to total_count of a repositories page, or
	// to installations_count of GET /app.
	TotalCountDelta int
	// OmitLast leaves that many entries off the end of a listing page while
	// total_count stays what it was.
	OmitLast int
	// Garbage answers 200 with a body that is not the documented JSON.
	Garbage bool
}

// Inject queues a fault.
func (s *Server) Inject(f Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Times == 0 {
		f.Times = 1
	}
	s.faults = append(s.faults, &f)
}

// ClearFaults removes every queued fault.
func (s *Server) ClearFaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = nil
}

// fault returns the first queued fault matching the request and uses it up.
func (s *Server) fault(endpoint string, page int, installation int64) *Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.faults {
		if (f.Endpoint != "" && f.Endpoint != endpoint) || (f.Page != 0 && f.Page != page) ||
			(f.Installation != 0 && f.Installation != installation) {
			continue
		}
		if f.Times > 0 {
			f.Times--
			if f.Times == 0 {
				s.faults = append(s.faults[:i], s.faults[i+1:]...)
			}
		}
		return f
	}
	return nil
}

// interrupt applies the faults that replace the whole response; it reports
// whether the request has been dealt with.
func (f *Fault) interrupt(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case f == nil:
		return false
	case f.Hang:
		<-r.Context().Done()
		return true
	case f.Drop:
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				// Part of a response, so that the client cannot quietly
				// retry on a fresh connection.
				_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 4096\r\n\r\n{\"total_count\": 2"))
				_ = conn.Close()
			}
		}
		return true
	case f.Status != 0:
		for k, v := range f.Header {
			w.Header().Set(k, v)
		}
		msg := f.Message
		if msg == "" {
			msg = "injected fault"
		}
		writeJSON(w, f.Status, map[string]string{"message": msg})
		return true
	case f.Garbage:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"total_count": "many", "repositories": [`))
		return true
	}
	return false
}

// Call is one request the server received.
type Call struct {
	Endpoint string
	Page     int
	// Status is what was answered; 0 when the request was hung or dropped.
	Status int
}

// Calls returns every request received so far.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// Count returns how many requests an endpoint received; every endpoint
// when the template is empty.
func (s *Server) Count(endpoint string) int {
	n := 0
	for _, c := range s.Calls() {
		if endpoint == "" || c.Endpoint == endpoint {
			n++
		}
	}
	return n
}

// ResetCalls forgets the requests received so far.
func (s *Server) ResetCalls() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

// BadJWTs returns how many requests carried an App JWT the server refused.
func (s *Server) BadJWTs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.badJWTs
}
