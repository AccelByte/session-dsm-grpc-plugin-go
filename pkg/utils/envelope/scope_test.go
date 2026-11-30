// Copyright (c) 2026 AccelByte Inc. All Rights Reserved.
// This is licensed software from AccelByte Inc, for limitations
// and restrictions contact your company contract manager.

package envelope

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	"session-dsm-grpc-plugin/pkg/observability"
)

// captured is one log record plus the span the handler saw in its context.
type captured struct {
	level slog.Level
	msg   string
	span  oteltrace.SpanContext
	attrs map[string]string
}

// captureHandler records what reaches the handler, including attrs bound with Logger.With.
type captureHandler struct {
	mu      *sync.Mutex
	records *[]captured
	bound   []slog.Attr
}

func newCaptureHandler() captureHandler {
	return captureHandler{mu: &sync.Mutex{}, records: &[]captured{}}
}

func (h captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h captureHandler) Handle(ctx context.Context, r slog.Record) error {
	attrs := map[string]string{}
	for _, a := range h.bound {
		attrs[a.Key] = a.Value.String()
	}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})

	h.mu.Lock()
	defer h.mu.Unlock()
	*h.records = append(*h.records, captured{
		level: r.Level,
		msg:   r.Message,
		span:  oteltrace.SpanContextFromContext(ctx),
		attrs: attrs,
	})

	return nil
}

func (h captureHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return captureHandler{mu: h.mu, records: h.records, bound: append(append([]slog.Attr{}, h.bound...), attrs...)}
}

func (h captureHandler) WithGroup(string) slog.Handler { return h }

func setup(t *testing.T) (*tracetest.SpanRecorder, captureHandler) {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	previousTP := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))

	handler := newCaptureHandler()
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(handler))

	t.Cleanup(func() {
		otel.SetTracerProvider(previousTP)
		slog.SetDefault(previousLogger)
	})

	return recorder, handler
}

func TestScope_UsesAppTracerAndBindsLogsToSpan(t *testing.T) {
	recorder, handler := setup(t)

	root := NewRootScope(context.Background(), "SessionDsm.CreateGameSession", "")
	root.Log.Info("root line")
	child := root.NewChildScope("GCPVM.CreateGameSession")
	child.Log.Info("child line")
	child.Finish()
	root.Finish()

	_, appSpan := observability.StartSpan(context.Background(), "reference")
	appSpan.End()

	spans := recorder.Ended()
	if len(spans) != 3 {
		t.Fatalf("want 3 ended spans, got %d", len(spans))
	}
	appScope := spans[2].InstrumentationScope().Name
	for _, s := range spans[:2] {
		if got := s.InstrumentationScope().Name; got != appScope {
			t.Errorf("span %q uses tracer scope %q, want the app's single tracer %q", s.Name(), got, appScope)
		}
	}
	childSpan, rootSpan := spans[0], spans[1]
	if childSpan.Parent().SpanID() != rootSpan.SpanContext().SpanID() {
		t.Errorf("child span parent = %s, want root %s", childSpan.Parent().SpanID(), rootSpan.SpanContext().SpanID())
	}

	records := *handler.records
	if len(records) != 2 {
		t.Fatalf("want 2 log records, got %d", len(records))
	}
	if records[0].span.SpanID() != rootSpan.SpanContext().SpanID() {
		t.Errorf("root line logged with span %s, want %s", records[0].span.SpanID(), rootSpan.SpanContext().SpanID())
	}
	if records[1].span.SpanID() != childSpan.SpanContext().SpanID() {
		t.Errorf("child line logged with span %s, want %s", records[1].span.SpanID(), childSpan.SpanContext().SpanID())
	}
	if _, ok := records[0].attrs[observability.AttrAGSTraceID]; ok {
		t.Errorf("%s logged although no AGS trace ID was given", observability.AttrAGSTraceID)
	}
}

func TestScope_RecordsAGSTraceIDWhenGiven(t *testing.T) {
	recorder, handler := setup(t)

	scope := NewRootScope(context.Background(), "SessionDsm.CreateGameSession", "ab-trace-1")
	scope.Log.Info("line")
	scope.NewChildScope("child").Finish()
	scope.Finish()

	if got := (*handler.records)[0].attrs[observability.AttrAGSTraceID]; got != "ab-trace-1" {
		t.Errorf("log %s = %q, want ab-trace-1", observability.AttrAGSTraceID, got)
	}

	root := recorder.Ended()[1]
	found := false
	for _, kv := range root.Attributes() {
		if string(kv.Key) == observability.AttrAGSTraceID && kv.Value.AsString() == "ab-trace-1" {
			found = true
		}
	}
	if !found {
		t.Errorf("root span missing %s=ab-trace-1, got %v", observability.AttrAGSTraceID, root.Attributes())
	}
	if root.SpanContext().TraceID().String() == "ab-trace-1" {
		t.Error("AGS trace ID must not replace the OTel trace ID")
	}
}

func TestScope_RecordErrorLogsOnceThroughScopeLogger(t *testing.T) {
	recorder, handler := setup(t)

	scope := NewRootScope(context.Background(), "SessionDsm.CreateGameSession", "")
	observability.RecordError(scope.Ctx, errors.New("boom"), "Failed to claim DS from AMS")
	scope.Finish()

	span := recorder.Ended()[0]
	if span.Status().Code != codes.Error {
		t.Errorf("span status = %v, want Error", span.Status().Code)
	}

	records := *handler.records
	if len(records) != 1 || records[0].level != slog.LevelError {
		t.Fatalf("want exactly one ERROR record, got %+v", records)
	}
	if records[0].span.SpanID() != span.SpanContext().SpanID() {
		t.Errorf("error logged with span %s, want %s", records[0].span.SpanID(), span.SpanContext().SpanID())
	}
	if _, ok := records[0].attrs[versionField]; !ok {
		t.Errorf("error line missing scope field %s: logger did not come from the scope", versionField)
	}
}
