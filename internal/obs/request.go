package obs

import (
	"context"
	"sync"
)

// RequestInfo is what handlers learn about a request and the request
// middleware reports once it is done. It never holds credentials.
type RequestInfo struct {
	mu      sync.Mutex
	subject string
}

type requestInfoKey struct{}

// WithRequestInfo returns a context carrying a fresh RequestInfo.
func WithRequestInfo(ctx context.Context) (context.Context, *RequestInfo) {
	info := &RequestInfo{}
	return context.WithValue(ctx, requestInfoKey{}, info), info
}

// SetSubject records who the request was authenticated as. It is a no-op
// when the context carries no RequestInfo.
func SetSubject(ctx context.Context, subject string) {
	if info, ok := ctx.Value(requestInfoKey{}).(*RequestInfo); ok {
		info.mu.Lock()
		info.subject = subject
		info.mu.Unlock()
	}
}

// Subject returns the authenticated subject, "" for an anonymous request.
func (i *RequestInfo) Subject() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.subject
}
