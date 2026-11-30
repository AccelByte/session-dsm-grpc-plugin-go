// Copyright (c) 2021-2023 AccelByte Inc. All Rights Reserved.
// This is licensed software from AccelByte Inc, for limitations
// and restrictions contact your company contract manager.

package envelope

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"

	"session-dsm-grpc-plugin/pkg/constants"
	"session-dsm-grpc-plugin/pkg/observability"
)

const (
	gitHashField            = "gitHash"
	versionField            = "serviceVersion"
	roleSeedingVersionField = "roleSeedingVersion"
)

// Scope used as the envelope to combine and transport request-related information by the chain of function calls.
//
// Spans come from the app's single tracer (observability.Tracer), and Log is bound to the scope's
// span, so every line written through it carries trace_id and span_id even without a context.
// Ctx carries the same logger, so observability.RecordError(scope.Ctx, ...) logs through it too.
type Scope struct {
	Ctx     context.Context //nolint:containedctx
	TraceID string
	span    oteltrace.Span
	Log     *slog.Logger
	baseLog *slog.Logger
}

func ChildScopeFromRemoteScope(ctx context.Context, name string, traceID string) *Scope {
	tracerCtx, span := observability.Tracer().Start(ctx, name)

	return newScope(tracerCtx, span, traceID, rootLogger(traceID))
}

// NewRootScope starts a span named name under rootCtx. abTraceID is the AGS X-Ab-TraceID, if the
// caller has one; it is recorded as ags.trace_id and never replaces the OTel trace ID.
func NewRootScope(rootCtx context.Context, name string, abTraceID string) *Scope {
	ctx, span := observability.Tracer().Start(rootCtx, name)

	return newScope(ctx, span, abTraceID, rootLogger(abTraceID))
}

func rootLogger(abTraceID string) *slog.Logger {
	logger := slog.Default().With(
		versionField, constants.VERSION,
		gitHashField, constants.GIT_HASH,
		roleSeedingVersionField, constants.ROLE_SEEDING_VERSION,
	)
	if abTraceID != "" {
		logger = logger.With(observability.AttrAGSTraceID, abTraceID)
	}

	return logger
}

func newScope(ctx context.Context, span oteltrace.Span, abTraceID string, baseLog *slog.Logger) *Scope {
	if abTraceID != "" {
		span.SetAttributes(attribute.String(observability.AttrAGSTraceID, abTraceID))
	}

	log := slog.New(spanBoundHandler{Handler: baseLog.Handler(), ctx: ctx})

	return &Scope{
		Ctx:     observability.ContextWithLogger(ctx, log),
		TraceID: abTraceID,
		span:    span,
		Log:     log,
		baseLog: baseLog,
	}
}

// spanBoundHandler hands the scope's context to the handler when a record is logged without one
// (scope.Log.Info rather than InfoContext), so observability's traceHandler can still add
// trace_id and span_id. A context passed explicitly that carries its own span wins.
type spanBoundHandler struct {
	slog.Handler
	ctx context.Context //nolint:containedctx
}

func (h spanBoundHandler) Handle(ctx context.Context, r slog.Record) error {
	if !oteltrace.SpanContextFromContext(ctx).IsValid() {
		ctx = h.ctx
	}

	return h.Handler.Handle(ctx, r)
}

func (h spanBoundHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return spanBoundHandler{Handler: h.Handler.WithAttrs(attrs), ctx: h.ctx}
}

func (h spanBoundHandler) WithGroup(name string) slog.Handler {
	return spanBoundHandler{Handler: h.Handler.WithGroup(name), ctx: h.ctx}
}

// SetSession tags the scope span with the game namespace and session the request targets.
func (s *Scope) SetSession(namespace, sessionID string) {
	s.span.SetAttributes(
		attribute.String(observability.AttrAGSNamespace, namespace),
		attribute.String(observability.AttrAGSSessionID, sessionID),
	)
}

// Finish finishes current scope.
func (s *Scope) Finish() {
	s.span.End()
}

// TraceTag sends a tag into tracer.
func (s *Scope) TraceTag(key, value string) {
	s.AddBaggage(key, value)
}

// AddBaggage adds metadata to the span. Use SetAttributes for other value objects besides a String.
func (s *Scope) AddBaggage(key string, value string) {
	s.span.SetAttributes(attribute.String(key, value))
}

// GetSpanContextString gets scope span context string.
func (s *Scope) GetSpanContextString() string {
	return s.span.SpanContext().SpanID().String()
}

// NewChildScope creates new child Scope.
func (s *Scope) NewChildScope(name string) *Scope {
	ctx, span := observability.Tracer().Start(s.Ctx, name)

	return newScope(ctx, span, "", s.baseLog).withTraceID(s.TraceID)
}

// NewChildScope creates new child Scope.
func (s *Scope) NewChildScopeWithTimeout(name string, timeout time.Duration) *Scope {
	ctx, _ := context.WithTimeout(s.Ctx, timeout) //nolint:govet
	ctx, span := observability.Tracer().Start(ctx, name)

	return newScope(ctx, span, "", s.baseLog).withTraceID(s.TraceID)
}

// withTraceID carries the parent's AGS trace ID onto a child without re-tagging the child span:
// it is already on the root span and in baseLog.
func (s *Scope) withTraceID(abTraceID string) *Scope {
	s.TraceID = abTraceID

	return s
}

func (s Scope) SetName(name string) {
	s.span.SetName(name)
}

// SetAttributes adds attributes onto a span based on the value object type
//
//nolint:cyclop
func (s *Scope) SetAttributes(key string, value interface{}) {
	switch v := value.(type) {
	case bool:
		s.span.SetAttributes(attribute.Bool(key, v))
	case string:
		s.span.SetAttributes(attribute.String(key, v))
	case int:
		s.span.SetAttributes(attribute.Int(key, v))
	case int64:
		s.span.SetAttributes(attribute.Int64(key, v))
	case float64:
		s.span.SetAttributes(attribute.Float64(key, v))
	case []bool:
		s.span.SetAttributes(attribute.BoolSlice(key, v))
	case []string:
		s.span.SetAttributes(attribute.StringSlice(key, v))
	case []int:
		s.span.SetAttributes(attribute.IntSlice(key, v))
	case []int64:
		s.span.SetAttributes(attribute.Int64Slice(key, v))
	case []float64:
		s.span.SetAttributes(attribute.Float64Slice(key, v))
	default:
		slog.Error("could not set a span attribute", "type", fmt.Sprintf("%T", value))
	}
}

// TraceEvent creates a human-readable message on the span -- typically representing that "something happened".
func (s *Scope) TraceEvent(eventMessage string) {
	s.span.AddEvent(eventMessage)
}

// SetLogger allows for setting a different logger than the default std logger. This is mostly useful for testing.
func (s *Scope) SetLogger(logger *slog.Logger) {
	if s.TraceID != "" {
		logger = logger.With(observability.AttrAGSTraceID, s.TraceID)
	}
	s.baseLog = logger
	s.Log = slog.New(spanBoundHandler{Handler: logger.Handler(), ctx: s.Ctx})
	s.Ctx = observability.ContextWithLogger(s.Ctx, s.Log)
}
