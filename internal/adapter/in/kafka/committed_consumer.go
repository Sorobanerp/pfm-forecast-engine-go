package kafka

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/observability"

	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/application/port"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/domain"
	kafkago "github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl/scram"
)

const LedgerEntryCommittedTopic = "ledger.entry.committed"

type LedgerCommittedConsumer struct {
	reader          *kafkago.Reader
	forecastUseCase port.ForecastUseCase
}

func NewLedgerCommittedConsumer(brokers []string, groupID string, forecastUseCase port.ForecastUseCase) *LedgerCommittedConsumer {
	var r *kafkago.Reader
	if len(brokers) > 0 {
		cfg := kafkago.ReaderConfig{
			Brokers:  brokers,
			GroupID:  groupID,
			Topic:    LedgerEntryCommittedTopic,
			MinBytes: 1,
			MaxBytes: 10e6,
		}
		username := strings.TrimSpace(os.Getenv("KAFKA_USERNAME"))
		if username == "" {
			username = strings.TrimSpace(os.Getenv("KAFKA_SASL_USERNAME"))
		}
		password := strings.TrimSpace(os.Getenv("KAFKA_PASSWORD"))
		if password == "" {
			password = strings.TrimSpace(os.Getenv("KAFKA_SASL_PASSWORD"))
		}
		if username != "" && password != "" {
			algo := scram.SHA256
			if strings.EqualFold(strings.TrimSpace(os.Getenv("KAFKA_SASL_MECHANISM")), "SCRAM-SHA-512") {
				algo = scram.SHA512
			}
			if mech, err := scram.Mechanism(algo, username, password); err == nil {
				cfg.Dialer = &kafkago.Dialer{
					Timeout:       10 * time.Second,
					DualStack:     true,
					SASLMechanism: mech,
					TLS:           &tls.Config{MinVersion: tls.VersionTLS13},
				}
			}
		}
		r = kafkago.NewReader(cfg)
	}
	return &LedgerCommittedConsumer{
		reader:          r,
		forecastUseCase: forecastUseCase,
	}
}

// ProcessMessagePayload parses a `ledger.entry.committed` payload, recalculates the monthly Run-Rate
// and updates the read-model cache in < 25ms.
func (c *LedgerCommittedConsumer) ProcessMessagePayload(
	ctx context.Context,
	payload []byte,
) (domain.RunRateForecastResult, time.Duration, error) {
	start := time.Now()
	var event port.LedgerEntryCommittedEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return domain.RunRateForecastResult{}, 0, err
	}
	validatedTenant, err := observability.ValidateTenantUUID(event.TenantID)
	if err != nil {
		return domain.RunRateForecastResult{}, 0, err
	}
	event.TenantID = validatedTenant
	ctx = observability.ContextWithTenantID(ctx, validatedTenant)
	res, err := c.forecastUseCase.HandleCommittedLedgerEvent(ctx, event)
	elapsed := time.Since(start)
	return res, elapsed, err
}

// ProcessMessage handles a Kafka message: it restores the trace context from the
// `traceparent` header (or event metadata.trace_id) and the tenant from the event.
func (c *LedgerCommittedConsumer) ProcessMessage(
	ctx context.Context,
	msg kafkago.Message,
) (domain.RunRateForecastResult, time.Duration, error) {
	return c.ProcessMessagePayload(ContextFromMessage(ctx, msg), msg.Value)
}

// ContextFromMessage enriches ctx with traceparent and tenant_id from a Kafka message.
func ContextFromMessage(ctx context.Context, msg kafkago.Message) context.Context {
	var env struct {
		TenantID string `json:"tenant_id"`
		Metadata struct {
			TraceID     string `json:"trace_id"`
			Traceparent string `json:"traceparent"`
		} `json:"metadata"`
	}
	_ = json.Unmarshal(msg.Value, &env)

	tp := ""
	for _, h := range msg.Headers {
		if h.Key == observability.TraceparentHeader {
			tp = string(h.Value)
			break
		}
	}
	if tp == "" && env.Metadata.Traceparent != "" {
		tp = env.Metadata.Traceparent
	}
	if tp == "" && env.Metadata.TraceID != "" {
		tp = observability.TraceparentFromTraceID(env.Metadata.TraceID)
	}
	ctx = observability.ContextWithTraceparent(ctx, tp)
	if observability.IsValidTenantUUID(env.TenantID) {
		ctx = observability.ContextWithTenantID(ctx, env.TenantID)
	}
	return ctx
}

func (c *LedgerCommittedConsumer) Close() error {
	if c.reader != nil {
		return c.reader.Close()
	}
	return nil
}
