package observability

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	TraceparentHeader = "traceparent"
	TenantIDHeader    = "x-tenant-id"
)

type tenantGetter interface{ GetTenantId() string }

func firstMD(md metadata.MD, key string) string {
	if v := md.Get(key); len(v) > 0 {
		return strings.TrimSpace(v[0])
	}
	return ""
}

// enrich extracts traceparent (generating if absent) and tenant id from incoming metadata.
func enrich(ctx context.Context) (context.Context, string) {
	md, _ := metadata.FromIncomingContext(ctx)
	tp := EnsureTraceparent(firstMD(md, TraceparentHeader))
	ctx = context.WithValue(ctx, ctxKeyTraceparent, tp)
	if t := firstMD(md, TenantIDHeader); t != "" {
		ctx = ContextWithTenantID(ctx, t)
	}
	return ctx, tp
}

func isPublicGrpcMethod(fullMethod string) bool {
	return strings.HasPrefix(fullMethod, "/grpc.health.v1.Health/") ||
		strings.HasPrefix(fullMethod, "/grpc.reflection.v1")
}

// UnaryServerInterceptor propagates W3C trace context + tenant into ctx, enforces strict
// Zero-Trust tenant UUID & cross-tenant validation on non-public RPCs, echoes the
// traceparent in response headers and emits one structured access log per call.
func UnaryServerInterceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		start := time.Now()
		ctx, tp := enrich(ctx)
		_ = grpc.SetHeader(ctx, metadata.Pairs(TraceparentHeader, tp))
		if !isPublicGrpcMethod(info.FullMethod) {
			authTenant := TenantIDFromContext(ctx)
			reqTenant := ""
			if tg, ok := req.(tenantGetter); ok {
				reqTenant = strings.TrimSpace(tg.GetTenantId())
			}
			validated, verr := ValidateTenantAccess(authTenant, reqTenant)
			if verr != nil {
				code := codes.Unauthenticated
				if verr == ErrCrossTenantAccess {
					code = codes.PermissionDenied
				}
				err := status.Error(code, verr.Error())
				logCall(ctx, logger, info.FullMethod, start, err)
				return nil, err
			}
			ctx = ContextWithTenantID(ctx, validated)
		}
		resp, err := h(ctx, req)
		logCall(ctx, logger, info.FullMethod, start, err)
		return resp, err
	}
}

type wrappedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (w wrappedStream) Context() context.Context { return w.ctx }

// StreamServerInterceptor is the streaming counterpart of UnaryServerInterceptor.
func StreamServerInterceptor(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		start := time.Now()
		ctx, tp := enrich(ss.Context())
		_ = ss.SetHeader(metadata.Pairs(TraceparentHeader, tp))
		if !isPublicGrpcMethod(info.FullMethod) {
			validated, verr := ValidateTenantUUID(TenantIDFromContext(ctx))
			if verr != nil {
				err := status.Error(codes.Unauthenticated, verr.Error())
				logCall(ctx, logger, info.FullMethod, start, err)
				return err
			}
			ctx = ContextWithTenantID(ctx, validated)
		}
		err := h(srv, wrappedStream{ServerStream: ss, ctx: ctx})
		logCall(ctx, logger, info.FullMethod, start, err)
		return err
	}
}

func logCall(ctx context.Context, logger *slog.Logger, method string, start time.Time, err error) {
	if logger == nil {
		return
	}
	attrs := []any{slog.String("grpc.method", method), slog.Int64("duration_ms", time.Since(start).Milliseconds())}
	if err != nil {
		logger.ErrorContext(ctx, "grpc call failed", append(attrs, slog.Any("error", err))...)
		return
	}
	logger.InfoContext(ctx, "grpc call completed", attrs...)
}
