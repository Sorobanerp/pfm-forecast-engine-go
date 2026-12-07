package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	grpcadapter "github.com/dantas-pfm/pfm-forecast-engine-go/internal/adapter/in/grpc"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/application/service"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/observability"
)

const (
	mainTestTenantA = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	mainTestTenantB = "f1e2d3c4-b5a6-4c7d-8e9f-1a2b3c4d5e6f"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveGrpcAddr(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default", nil, ":18110"},
		{"local default", map[string]string{"APP_ENV": "local"}, ":9091"},
		{"bare port", map[string]string{"GRPC_PORT": "9000"}, ":9000"},
		{"host and port", map[string]string{"GRPC_PORT": "127.0.0.1:9000"}, "127.0.0.1:9000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := resolveGrpcAddr(envMap(tt.env)); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestMuxRoutes(t *testing.T) {
	t.Setenv("APP_ENV", "local")
	mux := newMux(grpcadapter.NewForecastGrpcServer(service.NewForecastEngineService(nil)))
	valid := `{"tenant_id":"` + mainTestTenantA + `","contract_id":"c","amortization_system":"SAC","outstanding_balance":"1200.00","remaining_installments":12,"monthly_interest_rate":"0.01"}`
	crossTenant := `{"tenant_id":"` + mainTestTenantB + `","contract_id":"c","amortization_system":"SAC","outstanding_balance":"1200.00","remaining_installments":12,"monthly_interest_rate":"0.01"}`
	badTenantBody := `{"tenant_id":"not-a-uuid","contract_id":"c","amortization_system":"SAC","outstanding_balance":"1200.00","remaining_installments":12}`
	tests := []struct {
		name, method, path, body, tenantHdr string
		wantStatus                          int
		wantContains                        string
	}{
		{"health", http.MethodGet, "/health", "", "", http.StatusOK, `"status":"UP"`},
		{"simulate ok", http.MethodPost, "/pfm.v1.ForecastService/SimulateContractAmortization", valid, mainTestTenantA, http.StatusOK, `"installments_reduced":0`},
		{"missing auth tenant", http.MethodPost, "/pfm.v1.ForecastService/SimulateContractAmortization", valid, "", http.StatusUnauthorized, "authentication credentials"},
		{"invalid auth tenant", http.MethodPost, "/pfm.v1.ForecastService/SimulateContractAmortization", valid, "bad-uuid", http.StatusUnauthorized, "tenant_id UUID"},
		{"cross tenant rejected", http.MethodPost, "/pfm.v1.ForecastService/SimulateContractAmortization", crossTenant, mainTestTenantA, http.StatusForbidden, "cross-tenant"},
		{"invalid body tenant", http.MethodPost, "/pfm.v1.ForecastService/SimulateContractAmortization", badTenantBody, mainTestTenantA, http.StatusBadRequest, "tenant_id UUID"},
		{"bad json", http.MethodPost, "/pfm.v1.ForecastService/SimulateContractAmortization", "{", mainTestTenantA, http.StatusBadRequest, "invalid simulation request"},
		{"domain error", http.MethodPost, "/pfm.v1.ForecastService/SimulateContractAmortization", `{"tenant_id":"` + mainTestTenantA + `","outstanding_balance":"10","remaining_installments":0}`, mainTestTenantA, http.StatusUnprocessableEntity, "remaining installments"},
		{"wrong method", http.MethodGet, "/pfm.v1.ForecastService/SimulateContractAmortization", "", mainTestTenantA, http.StatusMethodNotAllowed, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			if tt.tenantHdr != "" {
				req.Header.Set(observability.TenantIDHeader, tt.tenantHdr)
			}
			mux.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status %d want %d body=%s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tt.wantContains) {
				t.Fatalf("body %q missing %q", rec.Body.String(), tt.wantContains)
			}
		})
	}
}

func TestRun_ShutsDownOnContextCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envMap(map[string]string{"GRPC_PORT": "127.0.0.1:0", "KAFKA_BROKERS": " k1:9092,k2:9092 ", "REDIS_ADDR": ""}))
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after cancel")
	}
}

func TestRun_ReturnsListenError(t *testing.T) {
	t.Parallel()
	err := run(context.Background(), envMap(map[string]string{"GRPC_PORT": "127.0.0.1:notaport", "REDIS_ADDR": "x"}))
	if err == nil {
		t.Fatal("expected listen error")
	}
}

func TestRun_LocalEnvAndKafkaBroker(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envMap(map[string]string{
			"APP_ENV":      "local",
			"GRPC_PORT":    "127.0.0.1:0",
			"KAFKA_BROKER": "localhost:9092",
		}))
	}()
	time.Sleep(80 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestH2CMultiplexHandler_AndHelpers(t *testing.T) {
	configureRuntimeMemory()

	tmp := t.TempDir()
	envFile := filepath.Join(tmp, ".env.local")
	if err := os.WriteFile(envFile, []byte("# comment\n\nINVALID_LINE\nTEST_PFM_FOO=\"bar\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_PFM_FOO", "")
	loadDotEnvLocal(envFile)
	if os.Getenv("TEST_PFM_FOO") != "bar" {
		t.Fatalf("expected TEST_PFM_FOO=bar, got %q", os.Getenv("TEST_PFM_FOO"))
	}
	loadDotEnvLocal(filepath.Join(tmp, "missing.env"))

	h := newH2CMultiplexHandler(grpcadapter.NewForecastGrpcServer(service.NewForecastEngineService(nil)))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set(observability.TenantIDHeader, mainTestTenantA)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Header().Get("traceparent") == "" {
		t.Fatal("expected traceparent response header")
	}
}
