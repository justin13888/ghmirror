package obs

import (
	"log"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
)

// LibraryLogInterval is how often, at most, a library's own error reaches
// the log. A collector that is gone fails every export, several times a
// minute, for as long as it is gone; one line a minute says so.
const LibraryLogInterval = time.Minute

// LibraryLogMessage is the msg of every record CaptureLibraryLogs writes.
const LibraryLogMessage = "opentelemetry error"

// CaptureLibraryLogs makes stderr ours alone. The OpenTelemetry SDK reports
// what it cannot return (a failed export above all) through a process-wide
// error handler and an internal logger, and both print plain lines to
// stderr by default; so does anything that uses the standard `log` package.
// All three are routed to logger at WARN, at most one record per
// LibraryLogInterval, the next one carrying how many were dropped since.
//
// It changes process-wide state, so only `serve` calls it. now is the clock.
func CaptureLibraryLogs(logger *slog.Logger, now func() time.Time) {
	l := &limitedLog{logger: logger, now: now}
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		if err != nil {
			l.warn(LibraryLogMessage, err.Error())
		}
	}))
	otel.SetLogger(logr.New(sdkSink{l}))
	log.SetFlags(0)
	log.SetPrefix("")
	log.SetOutput(stdLogWriter{l})
}

// limitedLog writes a WARN record at most once per LibraryLogInterval.
type limitedLog struct {
	logger *slog.Logger
	now    func() time.Time

	mu         sync.Mutex
	last       time.Time
	logged     bool
	suppressed int
}

func (l *limitedLog) warn(msg, detail string) {
	l.mu.Lock()
	now := l.now()
	if l.logged && now.Sub(l.last) < LibraryLogInterval && !now.Before(l.last) {
		l.suppressed++
		l.mu.Unlock()
		return
	}
	suppressed := l.suppressed
	l.last, l.logged, l.suppressed = now, true, 0
	l.mu.Unlock()
	l.logger.Warn(msg, "error", detail, "suppressed", suppressed)
}

// sdkSink is the SDK's internal logger: its errors and warnings (verbosity
// 1) are warnings here, its informational and debug output is dropped.
type sdkSink struct{ l *limitedLog }

func (sdkSink) Init(logr.RuntimeInfo)            {}
func (sdkSink) Enabled(level int) bool           { return level <= 1 }
func (s sdkSink) WithValues(...any) logr.LogSink { return s }
func (s sdkSink) WithName(string) logr.LogSink   { return s }

func (s sdkSink) Info(level int, msg string, _ ...any) {
	if level <= 1 {
		s.l.warn(LibraryLogMessage, msg)
	}
}

func (s sdkSink) Error(err error, msg string, _ ...any) {
	if err != nil {
		msg += ": " + err.Error()
	}
	s.l.warn(LibraryLogMessage, msg)
}

// stdLogWriter is the output of the standard `log` package.
type stdLogWriter struct{ l *limitedLog }

func (w stdLogWriter) Write(p []byte) (int, error) {
	w.l.warn("library log output", strings.TrimSpace(string(p)))
	return len(p), nil
}
