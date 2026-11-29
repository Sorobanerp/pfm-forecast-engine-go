package kafka

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/observability"

	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/application/port"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/domain"
	kafkago "github.com/segmentio/kafka-go"
)

const LedgerEntryCommittedTopic = "ledger.entry.committed"

type LedgerCommittedConsumer struct {
	reader          *kafkago.Reader
	forecastUseCase port.ForecastUseCase
}

func NewLedgerCommittedConsumer(brokers []string, groupID string, forecastUseCase port.ForecastUseCase) *LedgerCommittedConsumer {
	var r *kafkago.Reader
	if len(brokers) > 0 {
		r = kafkago.NewReader(kafkago.ReaderConfig{
			Brokers:  brokers,
			GroupID:  groupID,
			Topic:    LedgerEntryCommittedTopic,
			MinBytes: 1,
			MaxBytes: 10e6,
		})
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
	if env.TenantID != "" {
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
