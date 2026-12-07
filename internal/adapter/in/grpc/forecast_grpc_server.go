package grpcadapter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/application/port"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/domain"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/observability"
	pfmv1 "github.com/dantas-pfm/pfm-forecast-engine-go/pkg/contracts/pfmv1"
	"github.com/shopspring/decimal"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

type SimulateContractRequestDTO struct {
	TenantID                  string `json:"tenant_id"`
	ContractID                string `json:"contract_id"`
	AmortizationSystem        string `json:"amortization_system"`
	PrepaymentStrategy        string `json:"prepayment_strategy"`
	OutstandingBalance        string `json:"outstanding_balance"`
	RemainingInstallments     int    `json:"remaining_installments"`
	MonthlyInterestRate       string `json:"monthly_interest_rate"`
	ConsorcioAdminFeeRate     string `json:"consorcio_admin_fee_rate"`
	ConsorcioReadjustmentRate string `json:"consorcio_readjustment_rate"`
	MonthlyInsuranceAndFees   string `json:"monthly_insurance_and_fees"`
	ExtraAmortizationAmount   string `json:"extra_amortization_amount"`
	StartCompetenceMonth      string `json:"start_competence_month"`
}

type ForecastGrpcServer struct {
	simulateUseCase port.SimulateContractUseCase
	grpcServer      *grpc.Server
}

type forecastProtoBridge struct {
	pfmv1.UnimplementedForecastServiceServer
	parent *ForecastGrpcServer
}

func (b *forecastProtoBridge) SimulateContractAmortization(
	ctx context.Context,
	req *pfmv1.SimulateContractRequest,
) (*pfmv1.SimulateContractResponse, error) {
	system := "SAC"
	switch req.GetAmortizationSystem() {
	case pfmv1.AmortizationSystem_AMORTIZATION_SYSTEM_PRICE:
		system = "PRICE"
	case pfmv1.AmortizationSystem_AMORTIZATION_SYSTEM_CONSORCIO:
		system = "CONSORCIO"
	}

	strategy := "REDUCE_TERM"
	if req.GetPrepaymentStrategy() == pfmv1.PrepaymentStrategy_PREPAYMENT_STRATEGY_REDUCE_INSTALLMENT {
		strategy = "REDUCE_INSTALLMENT"
	}

	out, err := b.parent.SimulateContractAmortization(ctx, SimulateContractRequestDTO{
		TenantID:                req.GetTenantId(),
		ContractID:              req.GetContractId(),
		AmortizationSystem:      system,
		PrepaymentStrategy:      strategy,
		OutstandingBalance:      req.GetOutstandingBalance(),
		RemainingInstallments:   int(req.GetRemainingInstallments()),
		MonthlyInterestRate:     req.GetMonthlyInterestRate(),
		ConsorcioAdminFeeRate:   req.GetConsorcioAdminFeeRate(),
		MonthlyInsuranceAndFees: req.GetMonthlyInsuranceAndFees(),
		ExtraAmortizationAmount: req.GetExtraAmortizationAmount(),
	})
	if err != nil {
		switch {
		case errors.Is(err, observability.ErrCrossTenantAccess):
			return nil, status.Error(codes.PermissionDenied, err.Error())
		case errors.Is(err, observability.ErrInvalidTenantID):
			return nil, status.Error(codes.Unauthenticated, err.Error())
		default:
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}

	return &pfmv1.SimulateContractResponse{
		TenantId:                    out.TenantID,
		ContractId:                  out.ContractID,
		AmortizationSystem:          req.GetAmortizationSystem(),
		PrepaymentStrategy:          req.GetPrepaymentStrategy(),
		InstallmentsReduced:         int32(out.InstallmentsReduced), // #nosec G115 -- contract installments validated within int32 bounds
		MonthlyInstallmentReduction: out.MonthlyInstallmentReduction.StringFixed(2),
		InterestSavingsAmount:       out.InterestSavingsAmount.StringFixed(2),
		EffectiveRoiPercentage:      out.EffectiveRoiPercentage.StringFixed(2),
	}, nil
}

func NewForecastGrpcServer(simulateUseCase port.SimulateContractUseCase, loggers ...*slog.Logger) *ForecastGrpcServer {
	logger := slog.Default()
	if len(loggers) > 0 && loggers[0] != nil {
		logger = loggers[0]
	}
	grpcSrv := grpc.NewServer(
		grpc.ChainUnaryInterceptor(observability.UnaryServerInterceptor(logger)),
		grpc.ChainStreamInterceptor(observability.StreamServerInterceptor(logger)),
	) // nosemgrep: go.grpc.security.grpc-server-insecure-connection.grpc-server-insecure-connection
	s := &ForecastGrpcServer{
		simulateUseCase: simulateUseCase,
		grpcServer:      grpcSrv,
	}
	pfmv1.RegisterForecastServiceServer(grpcSrv, &forecastProtoBridge{parent: s})
	reflection.Register(grpcSrv)
	return s
}

func (s *ForecastGrpcServer) SimulateContractAmortization(
	ctx context.Context,
	req SimulateContractRequestDTO,
) (domain.ContractSimulationOutput, error) {
	ctxTenant := observability.TenantIDFromContext(ctx)
	if ctxTenant != "" {
		validated, err := observability.ValidateTenantAccess(ctxTenant, req.TenantID)
		if err != nil {
			return domain.ContractSimulationOutput{}, err
		}
		req.TenantID = validated
	} else {
		validated, err := observability.ValidateTenantUUID(req.TenantID)
		if err != nil {
			return domain.ContractSimulationOutput{}, err
		}
		req.TenantID = validated
	}

	balance, err := decimal.NewFromString(req.OutstandingBalance)
	if err != nil {
		return domain.ContractSimulationOutput{}, err
	}
	parse := func(field, v string) (decimal.Decimal, error) {
		d, perr := decimal.NewFromString(defaultZero(v))
		if perr != nil {
			return decimal.Zero, fmt.Errorf("invalid decimal for %s", field)
		}
		return d, nil
	}
	rate, err := parse("monthly_interest_rate", req.MonthlyInterestRate)
	if err != nil {
		return domain.ContractSimulationOutput{}, err
	}
	adminRate, err := parse("consorcio_admin_fee_rate", req.ConsorcioAdminFeeRate)
	if err != nil {
		return domain.ContractSimulationOutput{}, err
	}
	readjRate, err := parse("consorcio_readjustment_rate", req.ConsorcioReadjustmentRate)
	if err != nil {
		return domain.ContractSimulationOutput{}, err
	}
	fees, err := parse("monthly_insurance_and_fees", req.MonthlyInsuranceAndFees)
	if err != nil {
		return domain.ContractSimulationOutput{}, err
	}
	extra, err := parse("extra_amortization_amount", req.ExtraAmortizationAmount)
	if err != nil {
		return domain.ContractSimulationOutput{}, err
	}

	input := domain.ContractSimulationInput{
		TenantID:                  req.TenantID,
		ContractID:                req.ContractID,
		System:                    domain.AmortizationSystem(req.AmortizationSystem),
		Strategy:                  domain.PrepaymentStrategy(req.PrepaymentStrategy),
		OutstandingBalance:        balance,
		RemainingInstallments:     req.RemainingInstallments,
		MonthlyInterestRate:       rate,
		ConsorcioAdminFeeRate:     adminRate,
		ConsorcioReadjustmentRate: readjRate,
		MonthlyInsuranceAndFees:   fees,
		ExtraAmortizationAmount:   extra,
		StartCompetenceMonth:      req.StartCompetenceMonth,
	}
	return s.simulateUseCase.SimulateContractAmortization(ctx, input)
}

func (s *ForecastGrpcServer) Serve(listener net.Listener) error {
	return s.grpcServer.Serve(listener)
}

func (s *ForecastGrpcServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.grpcServer.ServeHTTP(w, r)
}

func (s *ForecastGrpcServer) GracefulStop() {
	s.grpcServer.GracefulStop()
}

func defaultZero(val string) string {
	if val == "" {
		return "0.0000"
	}
	return val
}
