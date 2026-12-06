package observability

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

type ctxKey int

const (
	ctxKeyTenant ctxKey = iota
	ctxKeyTraceparent
)

// redactedKeys are always replaced, regardless of the value content.
var redactedKeys = map[string]struct{}{
	"cpf": {}, "password": {}, "pdf_password": {}, "token": {}, "authorization": {},
	"card_number": {}, "secret": {}, "api_key": {},
}

const redactedValue = "[REDACTED]"

// ContextWithTenantID stores the tenant id for log correlation.
func ContextWithTenantID(ctx context.Context, tenantID string) context.Context {
	return context.WithValue(ctx, ctxKeyTenant, strings.TrimSpace(tenantID))
}

// TenantIDFromContext returns the tenant id stored in ctx ("" if none).
func TenantIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyTenant).(string)
	return v
}

// ContextWithTraceparent validates/generates a W3C traceparent and stores it in ctx.
func ContextWithTraceparent(ctx context.Context, incoming string) context.Context {
	return context.WithValue(ctx, ctxKeyTraceparent, EnsureTraceparent(incoming))
}

// TraceparentFromContext returns the W3C traceparent stored in ctx ("" if none).
func TraceparentFromContext(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyTraceparent).(string)
	return v
}

// TraceparentFromTraceID builds a traceparent from a bare 32-hex trace id (new span id).
// Falls back to a fully generated traceparent when traceID is invalid.
func TraceparentFromTraceID(traceID string) string {
	t := strings.ToLower(strings.TrimSpace(traceID))
	if len(t) != 32 {
		return EnsureTraceparent("")
	}
	if _, err := hex.DecodeString(t); err != nil || t == strings.Repeat("0", 32) {
		return EnsureTraceparent("")
	}
	gen := strings.Split(EnsureTraceparent(""), "-")
	return "00-" + t + "-" + gen[2] + "-01"
}

// ddID converts the lower 64 bits of a hex id to the decimal form Datadog expects.
func ddID(hexID string) string {
	b, err := hex.DecodeString(hexID)
	if err != nil || len(b) < 8 {
		return "0"
	}
	return strconv.FormatUint(binary.BigEndian.Uint64(b[len(b)-8:]), 10)
}

// ctxHandler injects per-request correlation attributes from the context.
type ctxHandler struct{ slog.Handler }

func (h ctxHandler) Handle(ctx context.Context, r slog.Record) error {
	if t := TenantIDFromContext(ctx); t != "" {
		r.AddAttrs(slog.String("tenant_id", t))
	}
	if tp := TraceparentFromContext(ctx); tp != "" {
		if parts := strings.Split(tp, "-"); len(parts) == 4 {
			r.AddAttrs(
				slog.String("trace_id", parts[1]),
				slog.String("span_id", parts[2]),
				slog.String("traceparent", tp),
				slog.String("dd.trace_id", ddID(parts[1])),
				slog.String("dd.span_id", ddID(parts[2])),
			)
		}
	}
	return h.Handler.Handle(ctx, r)
}

func (h ctxHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return ctxHandler{h.Handler.WithAttrs(a)}
}

func (h ctxHandler) WithGroup(n string) slog.Handler {
	return ctxHandler{h.Handler.WithGroup(n)}
}

func sanitizeAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 {
		switch a.Key {
		case slog.TimeKey:
			a.Key = "timestamp"
			return a
		case slog.MessageKey:
			a.Key = "message"
			a.Value = slog.StringValue(MaskSensitivePII(a.Value.String()))
			return a
		case slog.LevelKey:
			return a
		}
	}
	if _, ok := redactedKeys[strings.ToLower(a.Key)]; ok {
		a.Value = slog.StringValue(redactedValue)
		return a
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(MaskSensitivePII(v.String()))
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			a.Value = slog.StringValue(MaskSensitivePII(err.Error()))
		} else if s, ok := v.Any().(interface{ String() string }); ok {
			a.Value = slog.StringValue(MaskSensitivePII(s.String()))
		}
	}
	return a
}

// NewLogger builds the service JSON logger (stdout-friendly) with PII masking and
// context-aware trace/tenant correlation. env: DD_ENV, fallback APP_ENV; version: DD_VERSION.
func NewLogger(w io.Writer, getenv func(string) string, service string) *slog.Logger {
	env := strings.TrimSpace(getenv("DD_ENV"))
	if env == "" {
		env = strings.TrimSpace(getenv("APP_ENV"))
	}
	if env == "" {
		env = "local"
	}
	version := strings.TrimSpace(getenv("DD_VERSION"))
	if version == "" {
		version = "unknown"
	}
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo, ReplaceAttr: sanitizeAttr})
	return slog.New(ctxHandler{base}).With(
		slog.String("service", service),
		slog.String("env", env),
		slog.String("version", version),
	)
}

// NewStdoutLogger is NewLogger bound to os.Stdout.
func NewStdoutLogger(getenv func(string) string, service string) *slog.Logger {
	return NewLogger(os.Stdout, getenv, service)
}
