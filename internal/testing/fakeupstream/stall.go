package fakeupstream

import (
	"context"
	"net/http"
	"sync"
)

// stall makes pack responses hang part-way, as a dying connection would.
type stall struct {
	after    int64
	release  chan struct{}
	once     sync.Once
	reached  chan struct{}
	reachedO sync.Once
}

// StallFetchAfter makes every later pack response stop after n bytes and
// hang until Release is called or the client goes away. The returned channel
// is closed when a response first hits the limit.
func (s *Server) StallFetchAfter(n int64) <-chan struct{} {
	st := &stall{after: n, release: make(chan struct{}), reached: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stall = st
	return st.reached
}

// Release lets stalled responses continue and disables stalling.
func (s *Server) Release() {
	s.mu.Lock()
	st := s.stall
	s.stall = nil
	s.mu.Unlock()
	if st != nil {
		st.once.Do(func() { close(st.release) })
	}
}

type stallWriter struct {
	http.ResponseWriter
	st      *stall
	ctx     context.Context
	written int64
}

func (w *stallWriter) Write(p []byte) (int, error) {
	total := 0
	if room := w.st.after - w.written; room < int64(len(p)) {
		if room > 0 {
			n, err := w.ResponseWriter.Write(p[:room])
			w.written += int64(n)
			total += n
			if err != nil {
				return total, err
			}
			p = p[room:]
		}
		if f, ok := w.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
		w.st.reachedO.Do(func() { close(w.st.reached) })
		select {
		case <-w.st.release:
		case <-w.ctx.Done():
			return total, w.ctx.Err()
		}
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	return total + n, err
}
