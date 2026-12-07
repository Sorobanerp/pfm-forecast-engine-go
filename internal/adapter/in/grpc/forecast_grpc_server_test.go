package grpcadapter

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/domain"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/observability"
	pfmv1 "github.com/dantas-pfm/pfm-forecast-engine-go/pkg/contracts/pfmv1"
	"github.com/shopspring/decimal"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	testTenantA = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	testTenantB = "f1e2d3c4-b5a6-4c7d-8e9f-1a2b3c4d5e6f"
)

type fakeUseCase struct {
	got domain.ContractSimulationInput
	out domain.ContractSimulationOutput
	err error
}

func (f *fakeUseCase) SimulateContractAmortization(_ context.Context, in domain.ContractSimulationInput) (domain.ContractSimulationOutput, error) {
	f.got = in
	return f.out, f.err
}

func TestSimulateContractAmortization_MapsRequest(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	tests := []struct {
		name    string
		req     SimulateContractRequestDTO
		ucErr   error
		wantErr error
		badNum  bool
		check   func(t *testing.T, in domain.ContractSimulationInput)
	}{
		{
			name: "full mapping",
			req: SimulateContractRequestDTO{
				TenantID: testTenantA, ContractID: "c", AmortizationSystem: "PRICE", PrepaymentStrategy: "REDUCE_TERM",
				OutstandingBalance: "1000.50", RemainingInstallments: 10, MonthlyInterestRate: "0.0085",
				ConsorcioAdminFeeRate: "0.16", ConsorcioReadjustmentRate: "0.05", MonthlyInsuranceAndFees: "12.34",
				ExtraAmortizationAmount: "100", StartCompetenceMonth: "2026-05",
			},
			check: func(t *testing.T, in domain.ContractSimulationInput) {
				if in.TenantID != testTenantA || in.ContractID != "c" || in.System != domain.AmortizationPrice || in.Strategy != domain.StrategyReduceTerm {
					t.Fatalf("bad identity mapping: %+v", in)
				}
				if !in.OutstandingBalance.Equal(decimal.RequireFromString("1000.50")) ||
					!in.MonthlyInterestRate.Equal(decimal.RequireFromString("0.0085")) ||
					!in.ConsorcioAdminFeeRate.Equal(decimal.RequireFromString("0.16")) ||
					!in.ConsorcioReadjustmentRate.Equal(decimal.RequireFromString("0.05")) ||
					!in.MonthlyInsuranceAndFees.Equal(decimal.RequireFromString("12.34")) ||
					!in.ExtraAmortizationAmount.Equal(decimal.NewFromInt(100)) {
					t.Fatalf("bad decimal mapping: %+v", in)
				}
				if in.RemainingInstallments != 10 || in.StartCompetenceMonth != "2026-05" {
					t.Fatalf("bad scalar mapping: %+v", in)
				}
			},
		},
		{
			name: "optional fields default to zero",
			req:  SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "10", RemainingInstallments: 1},
			check: func(t *testing.T, in domain.ContractSimulationInput) {
				if !in.MonthlyInterestRate.IsZero() || !in.ConsorcioAdminFeeRate.IsZero() || !in.ConsorcioReadjustmentRate.IsZero() ||
					!in.MonthlyInsuranceAndFees.IsZero() || !in.ExtraAmortizationAmount.IsZero() {
					t.Fatalf("expected zero defaults: %+v", in)
				}
			},
		},
		{name: "blank tenant rejected", req: SimulateContractRequestDTO{OutstandingBalance: "10"}, wantErr: observability.ErrInvalidTenantID},
		{name: "invalid tenant uuid rejected", req: SimulateContractRequestDTO{TenantID: "not-a-uuid", OutstandingBalance: "10"}, wantErr: observability.ErrInvalidTenantID},
		{name: "invalid rate string rejected", req: SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "10", MonthlyInterestRate: "x"}, badNum: true},
		{name: "invalid admin rate rejected", req: SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "10", ConsorcioAdminFeeRate: "bad"}, badNum: true},
		{name: "invalid readj rate rejected", req: SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "10", ConsorcioReadjustmentRate: "bad"}, badNum: true},
		{name: "invalid fees string rejected", req: SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "10", MonthlyInsuranceAndFees: "1,5"}, badNum: true},
		{name: "invalid extra string rejected", req: SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "10", ExtraAmortizationAmount: "NaN"}, badNum: true},
		{name: "invalid balance", req: SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "abc"}, badNum: true},
		{name: "use case error propagated", req: SimulateContractRequestDTO{TenantID: testTenantA, OutstandingBalance: "10"}, ucErr: boom, wantErr: boom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			uc := &fakeUseCase{err: tt.ucErr}
			srv := NewForecastGrpcServer(uc)
			_, err := srv.SimulateContractAmortization(context.Background(), tt.req)
			switch {
			case tt.badNum:
				if err == nil {
					t.Fatal("expected parse error")
				}
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got %v want %v", err, tt.wantErr)
				}
			default:
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				tt.check(t, uc.got)
			}
		})
	}
}

func TestDefaultZero(t *testing.T) {
	t.Parallel()
	if got := defaultZero(""); got != "0.0000" {
		t.Fatalf("got %q", got)
	}
	if got := defaultZero("5"); got != "5" {
		t.Fatalf("got %q", got)
	}
}

func TestServeAndGracefulStop(t *testing.T) {
	t.Parallel()
	srv := NewForecastGrpcServer(&fakeUseCase{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback unavailable: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(lis) }()
	time.Sleep(50 * time.Millisecond)
	srv.GracefulStop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after GracefulStop")
	}
}

func TestSimulateContractAmortization_CrossTenantRejected(t *testing.T) {
	t.Parallel()
	srv := NewForecastGrpcServer(&fakeUseCase{})
	ctx := observability.ContextWithTenantID(context.Background(), testTenantA)
	_, err := srv.SimulateContractAmortization(ctx, SimulateContractRequestDTO{
		TenantID:           testTenantB,
		OutstandingBalance: "100.00",
	})
	if !errors.Is(err, observability.ErrCrossTenantAccess) {
		t.Fatalf("expected ErrCrossTenantAccess, got %v", err)
	}
}

func TestForecastProtoBridge_AndServeHTTP(t *testing.T) {
	t.Parallel()
	uc := &fakeUseCase{
		out: domain.ContractSimulationOutput{
			TenantID:                    testTenantA,
			ContractID:                  "ctr-1",
			InstallmentsReduced:         3,
			MonthlyInstallmentReduction: decimal.RequireFromString("120.50"),
			InterestSavingsAmount:       decimal.RequireFromString("450.00"),
			EffectiveRoiPercentage:      decimal.RequireFromString("12.34"),
		},
	}
	srv := NewForecastGrpcServer(uc)
	bridge := &forecastProtoBridge{parent: srv}

	// PRICE + REDUCE_INSTALLMENT
	resp, err := bridge.SimulateContractAmortization(
		observability.ContextWithTenantID(context.Background(), testTenantA),
		&pfmv1.SimulateContractRequest{
			TenantId:                testTenantA,
			ContractId:              "ctr-1",
			AmortizationSystem:      pfmv1.AmortizationSystem_AMORTIZATION_SYSTEM_PRICE,
			PrepaymentStrategy:      pfmv1.PrepaymentStrategy_PREPAYMENT_STRATEGY_REDUCE_INSTALLMENT,
			OutstandingBalance:      "1000.00",
			RemainingInstallments:   12,
			MonthlyInterestRate:     "0.01",
			ExtraAmortizationAmount: "100.00",
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetTenantId() != testTenantA || resp.GetInstallmentsReduced() != 3 || resp.GetInterestSavingsAmount() != "450.00" {
		t.Fatalf("unexpected resp: %+v", resp)
	}

	// CONSORCIO
	_, err = bridge.SimulateContractAmortization(
		observability.ContextWithTenantID(context.Background(), testTenantA),
		&pfmv1.SimulateContractRequest{
			TenantId:              testTenantA,
			AmortizationSystem:    pfmv1.AmortizationSystem_AMORTIZATION_SYSTEM_CONSORCIO,
			OutstandingBalance:    "5000.00",
			RemainingInstallments: 24,
		},
	)
	if err != nil {
		t.Fatalf("unexpected error for CONSORCIO: %v", err)
	}

	// Cross-tenant -> PermissionDenied
	_, err = bridge.SimulateContractAmortization(
		observability.ContextWithTenantID(context.Background(), testTenantA),
		&pfmv1.SimulateContractRequest{
			TenantId:           testTenantB,
			OutstandingBalance: "1000.00",
		},
	)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied, got %v", err)
	}

	// Missing tenant -> Unauthenticated
	_, err = bridge.SimulateContractAmortization(
		context.Background(),
		&pfmv1.SimulateContractRequest{OutstandingBalance: "1000.00"},
	)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}

	// Invalid decimal -> InvalidArgument
	_, err = bridge.SimulateContractAmortization(
		observability.ContextWithTenantID(context.Background(), testTenantA),
		&pfmv1.SimulateContractRequest{TenantId: testTenantA, OutstandingBalance: "bad"},
	)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}

	// ServeHTTP smoke check
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	srv.ServeHTTP(rec, req)
}
