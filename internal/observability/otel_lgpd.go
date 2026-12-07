package observability

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

const DefaultOtlpEndpoint = "http://datadog-agent.monitoring.svc.cluster.local:4318"

var (
	ErrInvalidTenantID   = errors.New("missing or invalid tenant_id UUID")
	ErrCrossTenantAccess = errors.New("cross-tenant access rejected")

	reCPF        = regexp.MustCompile(`\b\d{3}\.?\d{3}\.?\d{3}-\d{2}\b|\b\d{11}\b`)
	reCNPJ       = regexp.MustCompile(`\b\d{2}\.\d{3}\.\d{3}/\d{4}-\d{2}\b`)
	reEmail      = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)
	reBearer     = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
	reCPFKV      = regexp.MustCompile(`(?i)("?cpf"?\s*[:=]\s*"?)([^"\s,}]+)("?)`)
	rePAN        = regexp.MustCompile(`\b(?:\d[ -]*?){13,16}\b`)
	reCardKV     = regexp.MustCompile(`(?i)("?(?:card_?number|pan)"?\s*[:=]\s*"?)([^"\s,}]+)("?)`)
	rePasswordKV = regexp.MustCompile(`(?i)("?(?:pdf_?password|password|token|access_?token|refresh_?token|secret|api_?key|authorization)"?\s*[:=]\s*"?)([^"\s,}]+)("?)`)
	reW3CTrace   = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)
	reTenantUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// IsValidTenantUUID returns true when tenantID is a valid RFC 4122 UUID string.
func IsValidTenantUUID(tenantID string) bool {
	return reTenantUUID.MatchString(strings.TrimSpace(tenantID))
}

// ValidateTenantUUID trims and validates a standalone tenant_id UUID.
func ValidateTenantUUID(tenantID string) (string, error) {
	trimmed := strings.TrimSpace(tenantID)
	if !reTenantUUID.MatchString(trimmed) {
		return "", ErrInvalidTenantID
	}
	return trimmed, nil
}

// ValidateTenantAccess enforces Zero-Trust tenant isolation: the authenticated tenant must be
// a valid UUID, and if a request-level tenant_id is supplied it must be a valid UUID matching
// the authenticated tenant.
func ValidateTenantAccess(authenticatedTenantID, requestTenantID string) (string, error) {
	authTenant, err := ValidateTenantUUID(authenticatedTenantID)
	if err != nil {
		return "", ErrInvalidTenantID
	}
	reqTenant := strings.TrimSpace(requestTenantID)
	if reqTenant != "" {
		if !reTenantUUID.MatchString(reqTenant) {
			return "", ErrInvalidTenantID
		}
		if !strings.EqualFold(authTenant, reqTenant) {
			return "", ErrCrossTenantAccess
		}
	}
	return authTenant, nil
}

type OtlpRuntimeConfig struct {
	ServiceName   string
	Endpoint      string
	Noop          bool
	LogsInjection bool
}

func InitOtlpConfig(getenv func(string) string, defaultService string) OtlpRuntimeConfig {
	svc := strings.TrimSpace(getenv("OTEL_SERVICE_NAME"))
	if svc == "" {
		svc = defaultService
	}
	ep := strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	noop := false
	if ep == "" || strings.EqualFold(ep, "noop") {
		noop = true
		ep = DefaultOtlpEndpoint
	}
	logsInj := !strings.EqualFold(strings.TrimSpace(getenv("DD_LOGS_INJECTION")), "false")
	return OtlpRuntimeConfig{
		ServiceName:   svc,
		Endpoint:      ep,
		Noop:          noop,
		LogsInjection: logsInj,
	}
}

func EnsureTraceparent(incoming string) string {
	trimmed := strings.TrimSpace(incoming)
	if reW3CTrace.MatchString(trimmed) {
		return trimmed
	}
	var traceBytes [16]byte
	var spanBytes [8]byte
	_, _ = rand.Read(traceBytes[:])
	_, _ = rand.Read(spanBytes[:])
	return "00-" + hex.EncodeToString(traceBytes[:]) + "-" + hex.EncodeToString(spanBytes[:]) + "-01"
}

func PropagateTraceHeaders(inReq *http.Request, outHeaders http.Header) string {
	var incoming string
	if inReq != nil {
		incoming = inReq.Header.Get("traceparent")
	}
	tp := EnsureTraceparent(incoming)
	if outHeaders != nil {
		outHeaders.Set("traceparent", tp)
	}
	return tp
}

func MaskSensitivePII(raw string) string {
	if raw == "" {
		return ""
	}
	masked := reBearer.ReplaceAllString(raw, "Bearer [REDACTED]")
	masked = rePasswordKV.ReplaceAllString(masked, "${1}[REDACTED]${3}")
	masked = reCardKV.ReplaceAllString(masked, "${1}[PAN_MASKED]${3}")
	masked = reCPFKV.ReplaceAllString(masked, "${1}[CPF_MASKED]${3}")
	masked = reEmail.ReplaceAllString(masked, "[EMAIL_MASKED]")
	masked = reCNPJ.ReplaceAllString(masked, "[CNPJ_MASKED]")
	masked = rePAN.ReplaceAllString(masked, "[PAN_MASKED]")
	masked = reCPF.ReplaceAllString(masked, "[CPF_MASKED]")
	return masked
}

func FormatStructuredJSONLog(service, level, msg, traceparent string) string {
	tp := EnsureTraceparent(traceparent)
	parts := strings.Split(tp, "-")
	lvl := strings.ToUpper(strings.TrimSpace(level))
	if lvl == "" {
		lvl = "INFO"
	}
	payload := map[string]string{
		"level":       lvl,
		"dd.service":  service,
		"dd.env":      "production",
		"dd.version":  "0.1.0",
		"dd.trace_id": parts[1],
		"dd.span_id":  parts[2],
		"traceparent": tp,
		"message":     MaskSensitivePII(msg),
	}
	b, _ := json.Marshal(payload)
	return string(b)
}
