package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	grpcadapter "github.com/dantas-pfm/pfm-forecast-engine-go/internal/adapter/in/grpc"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/adapter/in/kafka"
	redisadapter "github.com/dantas-pfm/pfm-forecast-engine-go/internal/adapter/out/redis"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/application/service"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/observability"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

var healthResponseBytes = []byte(`{"status":"UP","service":"pfm-forecast-engine-go","port":9091,"reflection":true}`)

func configureRuntimeMemory() {
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) == "" {
		debug.SetMemoryLimit(140 * 1024 * 1024)
	}
	if strings.TrimSpace(os.Getenv("GOGC")) == "" {
		debug.SetGCPercent(60)
	}
}

func main() {
	configureRuntimeMemory()
	loadDotEnvLocal(".env.local")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv); err != nil {
		stop()
		slog.Error("forecast engine server error", slog.Any("error", err))
		os.Exit(1) //nolint:gocritic
	}
}

func loadDotEnvLocal(path string) {
	f, err := os.Open(path) // #nosec G304
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		if key != "" && os.Getenv(key) == "" {
			_ = os.Setenv(key, val)
		}
	}
}

// resolveGrpcAddr returns the listen address, defaulting the port and prefixing ":" when needed.
func resolveGrpcAddr(getenv func(string) string) string {
	grpcPort := getenv("GRPC_PORT")
	if grpcPort == "" {
		if strings.EqualFold(strings.TrimSpace(getenv("APP_ENV")), "local") {
			grpcPort = "9091"
		} else {
			grpcPort = "18110"
		}
	}
	if !strings.Contains(grpcPort, ":") {
		grpcPort = ":" + grpcPort
	}
	return grpcPort
}

func newMux(grpcSrv *grpcadapter.ForecastGrpcServer) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(healthResponseBytes) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter
	})
	mux.HandleFunc("POST /pfm.v1.ForecastService/SimulateContractAmortization", func(w http.ResponseWriter, r *http.Request) {
		var dto grpcadapter.SimulateContractRequestDTO
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&dto); err != nil {
			http.Error(w, `{"error":"invalid simulation request"}`, http.StatusBadRequest)
			return
		}
		out, err := grpcSrv.SimulateContractAmortization(r.Context(), dto)
		if err != nil {
			http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(out)
	})
	return mux
}

func newH2CMultiplexHandler(grpcSrv *grpcadapter.ForecastGrpcServer) http.Handler {
	mux := newMux(grpcSrv)
	mixed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcSrv.ServeHTTP(w, r)
			return
		}
		extractedCtx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := otel.Tracer("pfm-forecast-engine-go").Start(
			extractedCtx,
			r.Method+" "+r.URL.Path,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.request.method", r.Method),
				attribute.String("url.path", r.URL.Path),
			),
		)
		defer span.End()

		tp := observability.PropagateTraceHeaders(r, w.Header())
		if sc := span.SpanContext(); sc.IsValid() {
			tp = "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-01"
			w.Header().Set("traceparent", tp)
		}
		ctx = observability.ContextWithTraceparent(ctx, tp)
		if t := r.Header.Get(observability.TenantIDHeader); t != "" {
			ctx = observability.ContextWithTenantID(ctx, t)
			span.SetAttributes(attribute.String("pfm.tenant_id", t))
		}
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
	return h2c.NewHandler(mixed, &http2.Server{})
}

// run wires the service and blocks until ctx is cancelled or the HTTP server fails.
func run(ctx context.Context, getenv func(string) string) error {
	logger := observability.NewStdoutLogger(getenv, "pfm-forecast-engine-go")
	slog.SetDefault(logger)
	_ = observability.InitOtlpConfig(getenv, "pfm-forecast-engine-go")
	shutdownTracer, tracerErr := observability.InitOtlpTracer(ctx, getenv, "pfm-forecast-engine-go")
	if tracerErr != nil {
		logger.Warn("failed to initialize OTLP tracer provider", slog.String("err", tracerErr.Error()))
	} else {
		defer func() {
			shutCtx, shutCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer shutCancel()
			_ = shutdownTracer(shutCtx)
		}()
	}
	_ = otel.Tracer("pfm-forecast-engine-go")

	isLocal := strings.EqualFold(strings.TrimSpace(getenv("APP_ENV")), "local")
	redisAddr := getenv("REDIS_ADDR")
	if redisAddr == "" {
		if isLocal {
			redisAddr = "localhost:6379"
		} else {
			redisAddr = "localhost:16379"
		}
	}
	grpcPort := resolveGrpcAddr(getenv)

	cacheAdapter := redisadapter.NewRedisCacheAdapterFromEnv(redisAddr)
	engineService := service.NewForecastEngineService(cacheAdapter)
	brokers := "localhost:19092"
	if isLocal {
		brokers = "localhost:9092"
	}
	if v := strings.TrimSpace(getenv("KAFKA_BROKER")); v != "" {
		brokers = v
	} else if v := strings.TrimSpace(getenv("KAFKA_BROKERS")); v != "" {
		brokers = v
	}
	consumer := kafka.NewLedgerCommittedConsumer(strings.Split(brokers, ","), "pfm-forecast-engine-group", engineService)
	defer func() { _ = consumer.Close() }()

	grpcSrv := grpcadapter.NewForecastGrpcServer(engineService, logger)

	srv := &http.Server{
		Addr:              grpcPort,
		Handler:           newH2CMultiplexHandler(grpcSrv),
		ReadHeaderTimeout: 3 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening (HTTP/2 h2c & gRPC Server Reflection enabled)", slog.String("addr", grpcPort))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		grpcSrv.GracefulStop()
		return err
	case <-ctx.Done():
	}
	_ = srv.Close()
	grpcSrv.GracefulStop()
	return nil
}
