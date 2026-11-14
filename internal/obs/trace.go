package obs

import (
	"context"
	"fmt"
	"os"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// TracerName is the instrumentation scope every ghmirror span uses.
const TracerName = "github.com/justin13888/ghmirror"

// endpointEnv enables tracing when set. The exporter reads it, and the other
// standard OTEL_EXPORTER_OTLP_* variables, itself.
const endpointEnv = "OTEL_EXPORTER_OTLP_ENDPOINT"

// Tracing is a tracer provider plus the function that flushes and stops it.
type Tracing struct {
	Provider trace.TracerProvider
	// Enabled is false when spans are discarded.
	Enabled  bool
	flush    func(context.Context) error
	shutdown func(context.Context) error
}

// Tracer returns the ghmirror tracer of the provider.
func (t *Tracing) Tracer() trace.Tracer { return t.Provider.Tracer(TracerName) }

// Shutdown flushes pending spans. It is safe on a disabled Tracing.
func (t *Tracing) Shutdown(ctx context.Context) error {
	if t.shutdown == nil {
		return nil
	}
	return t.shutdown(ctx)
}

// Flush exports the spans that have ended so far without stopping the
// provider.
func (t *Tracing) Flush(ctx context.Context) error {
	if t.flush == nil {
		return nil
	}
	return t.flush(ctx)
}

// NoopTracing discards every span.
func NoopTracing() *Tracing {
	return &Tracing{Provider: noop.NewTracerProvider()}
}

// SetupTracing returns a no-op provider unless OTEL_EXPORTER_OTLP_ENDPOINT is
// set, in which case spans are batched to that endpoint over OTLP/HTTP.
func SetupTracing(ctx context.Context, serviceVersion string) (*Tracing, error) {
	if os.Getenv(endpointEnv) == "" {
		return NoopTracing(), nil
	}
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("create OTLP trace exporter: %w", err)
	}
	return NewTracing(exp, serviceVersion), nil
}

// NewTracing builds a recording provider around an exporter. SetupTracing
// uses it with the OTLP exporter; tests pass an in-memory one.
func NewTracing(exp sdktrace.SpanExporter, serviceVersion string) *Tracing {
	res := resource.NewSchemaless(
		attribute.String("service.name", "ghmirror"),
		attribute.String("service.version", serviceVersion),
	)
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	return &Tracing{Provider: tp, Enabled: true, flush: tp.ForceFlush, shutdown: tp.Shutdown}
}
