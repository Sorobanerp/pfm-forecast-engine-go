package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func lastLine(t *testing.T, b *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &out))
	return out
}

func TestLogger_FieldsAndContext(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(&buf, env(map[string]string{"DD_ENV": "prod", "APP_ENV": "x", "DD_VERSION": "1.2.3"}), "svc")
	ctx := ContextWithTenantID(ContextWithTraceparent(context.Background(), tp), "tenant-1")
	l.InfoContext(ctx, "hello")
	m := lastLine(t, &buf)
	assert.Equal(t, "INFO", m["level"])
	assert.Equal(t, "hello", m["message"])
	assert.NotEmpty(t, m["timestamp"])
	assert.Equal(t, "svc", m["service"])
	assert.Equal(t, "prod", m["env"])
	assert.Equal(t, "1.2.3", m["version"])
	assert.Equal(t, "tenant-1", m["tenant_id"])
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", m["trace_id"])
	assert.Equal(t, "00f067aa0ba902b7", m["span_id"])
	assert.Equal(t, tp, m["traceparent"])
	assert.Equal(t, "11803532876627986230", m["dd.trace_id"])
	assert.Equal(t, "67667974448284343", m["dd.span_id"])
}

func TestLogger_EnvFallbackAndNoContext(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(&buf, env(map[string]string{"APP_ENV": "staging"}), "svc")
	l.Info("x")
	m := lastLine(t, &buf)
	assert.Equal(t, "staging", m["env"])
	_, has := m["trace_id"]
	assert.False(t, has)
}

func TestLogger_NoPIILeak(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(&buf, env(nil), "svc")
	l.Info("user cpf 111.222.333-44 card 4111 1111 1111 1111 password=hunter2",
		"cpf", "11122233344", "password", "hunter2", "pdf_password", "p", "token", "tok123",
		"Authorization", "Bearer abc", "card_number", "4111111111111111", "secret", "s3", "api_key", "k",
		"note", "contact 11122233344", "err", errors.New("failed cpf=99988877766"),
		"user_cpf_in_group", "ok")
	out := buf.String()
	for _, leak := range []string{"11122233344", "111.222.333-44", "4111", "hunter2", "tok123", "Bearer abc", "s3\"", "99988877766"} {
		assert.NotContains(t, out, leak)
	}
	assert.Contains(t, out, "[REDACTED]")
}

func TestGrpcInterceptor_PropagatesAndEchoesTraceparent(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(&buf, env(nil), "svc")
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer(grpc.UnaryInterceptor(UnaryServerInterceptor(logger)), grpc.StreamInterceptor(StreamServerInterceptor(logger)))
	healthpb.RegisterHealthServer(srv, health.NewServer())
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	cli := healthpb.NewHealthClient(conn)

	// propagated
	ctx := metadata.AppendToOutgoingContext(context.Background(), "traceparent", tp, "x-tenant-id", "t-9")
	var hdr metadata.MD
	_, err = cli.Check(ctx, &healthpb.HealthCheckRequest{}, grpc.Header(&hdr))
	require.NoError(t, err)
	assert.Equal(t, []string{tp}, hdr.Get("traceparent"))
	m := lastLine(t, &buf)
	assert.Equal(t, tp, m["traceparent"])
	assert.Equal(t, "t-9", m["tenant_id"])

	// generated when absent
	hdr = nil
	_, err = cli.Check(context.Background(), &healthpb.HealthCheckRequest{}, grpc.Header(&hdr))
	require.NoError(t, err)
	require.Len(t, hdr.Get("traceparent"), 1)
	assert.Regexp(t, reW3CTrace, hdr.Get("traceparent")[0])
	assert.NotEqual(t, tp, hdr.Get("traceparent")[0])

	// stream
	hdr = nil
	st, err := cli.Watch(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	_, err = st.Recv()
	require.NoError(t, err)
	hdr, err = st.Header()
	require.NoError(t, err)
	assert.Equal(t, []string{tp}, hdr.Get("traceparent"))
}

func TestTraceparentFromTraceID(t *testing.T) {
	got := TraceparentFromTraceID("4BF92F3577B34DA6A3CE929D0E0E4736")
	assert.True(t, strings.HasPrefix(got, "00-4bf92f3577b34da6a3ce929d0e0e4736-"))
	assert.Regexp(t, reW3CTrace, got)
	assert.Regexp(t, reW3CTrace, TraceparentFromTraceID("bad"))
	assert.Regexp(t, reW3CTrace, TraceparentFromTraceID(strings.Repeat("0", 32)))
	assert.Regexp(t, reW3CTrace, TraceparentFromTraceID(strings.Repeat("z", 32)))
}

type stringerVal struct{ s string }

func (v stringerVal) String() string { return v.s }

func TestLogger_WithGroupStdoutAndHelpers(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger(&buf, env(nil), "svc").WithGroup("grp")
	l.Info("msg", "val", stringerVal{s: "email alice@example.com cnpj 12.345.678/0001-90 Bearer tok.abc.def"})
	out := buf.String()
	assert.NotContains(t, out, "alice@example.com")
	assert.NotContains(t, out, "12.345.678/0001-90")
	assert.NotContains(t, out, "tok.abc.def")
	assert.Contains(t, out, "[EMAIL_MASKED]")
	assert.Contains(t, out, "[CNPJ_MASKED]")
	assert.Contains(t, out, "Bearer [REDACTED]")
	assert.Equal(t, "0", ddID("not-hex"))
	assert.NotNil(t, NewStdoutLogger(env(nil), "svc"))
}

type fakeTenantReq struct{ id string }

func (f fakeTenantReq) GetTenantId() string { return f.id }

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f fakeServerStream) Context() context.Context      { return f.ctx }
func (f fakeServerStream) SetHeader(_ metadata.MD) error { return nil }

func TestGrpcInterceptors_StrictTenantValidation(t *testing.T) {
	const tenantA = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	const tenantB = "f1e2d3c4-b5a6-4c7d-8e9f-1a2b3c4d5e6f"

	var buf bytes.Buffer
	logger := NewLogger(&buf, env(nil), "svc")
	unary := UnaryServerInterceptor(logger)
	stream := StreamServerInterceptor(logger)
	info := &grpc.UnaryServerInfo{FullMethod: "/pfm.v1.ForecastService/SimulateContractAmortization"}
	sInfo := &grpc.StreamServerInfo{FullMethod: "/pfm.v1.ForecastService/WatchForecast"}

	// Missing x-tenant-id -> Unauthenticated
	_, err := unary(context.Background(), fakeTenantReq{id: tenantA}, info, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	// Invalid x-tenant-id -> Unauthenticated
	badCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(TenantIDHeader, "not-a-uuid"))
	_, err = unary(badCtx, fakeTenantReq{id: tenantA}, info, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	// Cross-tenant mismatch -> PermissionDenied
	ctxA := metadata.NewIncomingContext(context.Background(), metadata.Pairs(TenantIDHeader, tenantA))
	_, err = unary(ctxA, fakeTenantReq{id: tenantB}, info, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	// Matching valid tenant -> OK
	resp, err := unary(ctxA, fakeTenantReq{id: tenantA}, info, func(ctx context.Context, _ any) (any, error) {
		assert.Equal(t, tenantA, TenantIDFromContext(ctx))
		return "ok", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "ok", resp)

	// Nil logger does not panic
	_, err = UnaryServerInterceptor(nil)(ctxA, fakeTenantReq{id: tenantA}, info, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	require.NoError(t, err)

	// Stream missing tenant -> Unauthenticated
	err = stream(nil, fakeServerStream{ctx: context.Background()}, sInfo, func(any, grpc.ServerStream) error {
		return nil
	})
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	// Stream valid tenant -> OK
	err = stream(nil, fakeServerStream{ctx: ctxA}, sInfo, func(_ any, ss grpc.ServerStream) error {
		assert.Equal(t, tenantA, TenantIDFromContext(ss.Context()))
		return nil
	})
	require.NoError(t, err)
}

func TestValidateTenantAccess(t *testing.T) {
	const tenantA = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	const tenantB = "f1e2d3c4-b5a6-4c7d-8e9f-1a2b3c4d5e6f"

	assert.True(t, IsValidTenantUUID(tenantA))
	assert.False(t, IsValidTenantUUID(""))
	assert.False(t, IsValidTenantUUID("tenant-1"))

	got, err := ValidateTenantAccess(tenantA, "")
	require.NoError(t, err)
	assert.Equal(t, tenantA, got)

	got, err = ValidateTenantAccess(tenantA, strings.ToUpper(tenantA))
	require.NoError(t, err)
	assert.Equal(t, tenantA, got)

	_, err = ValidateTenantAccess(tenantA, "bad")
	assert.ErrorIs(t, err, ErrInvalidTenantID)

	_, err = ValidateTenantAccess(tenantA, tenantB)
	assert.ErrorIs(t, err, ErrCrossTenantAccess)

	_, err = ValidateTenantAccess("", tenantA)
	assert.ErrorIs(t, err, ErrInvalidTenantID)
}

func TestTracer_ParseHeadersAndInitOtlpTracer(t *testing.T) {
	hdrs := parseOtlpHeaders("Authorization=Basic%20abc123,invalid-pair,X-Custom=val,empty=")
	assert.Equal(t, "Basic abc123", hdrs["Authorization"])
	assert.Equal(t, "val", hdrs["X-Custom"])
	assert.Len(t, hdrs, 2)

	// Noop mode
	shutdown, err := InitOtlpTracer(context.Background(), env(nil), "svc")
	require.NoError(t, err)
	assert.NoError(t, shutdown(context.Background()))

	// HTTP endpoint with sample rate & headers
	shutdownHTTP, err := InitOtlpTracer(context.Background(), env(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318",
		"OTEL_EXPORTER_OTLP_HEADERS":  "X-Test=1",
		"OTEL_TRACES_SAMPLER_ARG":     "0.5",
		"DD_ENV":                      "staging",
		"DD_VERSION":                  "2.0.1",
	}), "svc")
	require.NoError(t, err)
	assert.NoError(t, shutdownHTTP(context.Background()))

	// HTTPS endpoint
	shutdownHTTPS, err := InitOtlpTracer(context.Background(), env(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com/otlp",
	}), "svc")
	require.NoError(t, err)
	assert.NoError(t, shutdownHTTPS(context.Background()))
}
