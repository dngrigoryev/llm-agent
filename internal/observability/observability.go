package observability

import (
	"context"
	"io"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

var Propagator = propagation.TraceContext{}

func Configure(ctx context.Context) (func(), error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		return func() {}, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "lab1-agent"))),
		sdktrace.WithBatcher(exporter, sdktrace.WithExportTimeout(5*time.Second)),
	)
	otel.SetTracerProvider(provider)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
		slog.Warn("OpenTelemetry export failed")
	}))
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := provider.Shutdown(ctx); err != nil {
			slog.Warn("OpenTelemetry shutdown failed")
		}
	}, nil
}

type taskKey struct{}

type taskFields struct {
	id      int64
	channel string
}

func WithTask(ctx context.Context, id int64, channel string) context.Context {
	return context.WithValue(ctx, taskKey{}, taskFields{id, channel})
}

func Start(ctx context.Context, name string, options ...trace.SpanStartOption) (context.Context, trace.Span) {
	if task, ok := ctx.Value(taskKey{}).(taskFields); ok {
		options = append(options, trace.WithAttributes(
			attribute.Int64("task_id", task.id), attribute.String("channel", task.channel)))
	}
	return otel.Tracer("lab1").Start(ctx, name, options...)
}

func End(ctx context.Context, logger *slog.Logger, event string, started time.Time, outcome string, failed bool, fields ...attribute.KeyValue) {
	fields = append(fields, attribute.Int64("duration_ms", time.Since(started).Milliseconds()), attribute.String("outcome", outcome))
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(fields...)
	level := slog.LevelInfo
	if failed {
		span.SetStatus(codes.Error, "")
		level = slog.LevelWarn
	}
	span.End()

	attrs := make([]slog.Attr, 0, len(fields))
	for _, field := range fields {
		attrs = append(attrs, slog.Any(string(field.Key), field.Value.AsInterface()))
	}
	logger.LogAttrs(ctx, level, event, attrs...)
}

func NewLogger(output io.Writer) *slog.Logger {
	return slog.New(contextHandler{slog.NewJSONHandler(output, nil)})
}

type contextHandler struct {
	slog.Handler
}

func (h contextHandler) Handle(ctx context.Context, record slog.Record) error {
	if task, ok := ctx.Value(taskKey{}).(taskFields); ok {
		record.AddAttrs(slog.Int64("task_id", task.id), slog.String("channel", task.channel))
	}
	if span := trace.SpanContextFromContext(ctx); span.IsValid() {
		record.AddAttrs(slog.String("trace_id", span.TraceID().String()), slog.String("span_id", span.SpanID().String()))
	}
	return h.Handler.Handle(ctx, record)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(attrs)}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(name)}
}
