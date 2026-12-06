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
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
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
