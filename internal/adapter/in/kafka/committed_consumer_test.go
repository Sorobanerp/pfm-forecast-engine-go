package kafka

import (
	"context"
	"testing"
	"time"

	redisadapter "github.com/dantas-pfm/pfm-forecast-engine-go/internal/adapter/out/redis"
	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/application/service"
	kafkago "github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKafkaConsumerAndRedisCacheUpdateUnder25ms(t *testing.T) {
	t.Parallel()

	// Empty addr uses resilient fallback memory so unit tests don't require external Redis daemon,
	// while exercising the full consumer -> service -> cache port pipeline.
	cache := redisadapter.NewResilientRedisCacheAdapter("")
	svc := service.NewForecastEngineService(cache)
	consumer := NewLedgerCommittedConsumer(nil, "test-group", svc)

	payload := []byte(`{
		"tenant_id": "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d",
		"idempotency_key": "sha256-evt-001",
		"journal_entry_id": "11111111-2222-3333-4444-555555555555",
		"posting_date": "2026-04-10",
		"total_amount": "2500.0000",
		"currency": "BRL",
		"category_code": "ALIMENTACAO",
		"subcategory_code": "RESTAURANTES_GASTRONOMIA",
		"direction": "DEBIT"
	}`)

	res, elapsed, err := consumer.ProcessMessagePayload(context.Background(), payload)
	if err != nil {
		t.Fatalf("unexpected error processing committed ledger event: %v", err)
	}
	if elapsed >= 25*time.Millisecond {
		t.Fatalf("SLO violation: expected recalculation + cache update < 25ms, took %v", elapsed)
	}
	if res.TenantID != "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d" {
		t.Fatalf("expected a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d, got %s", res.TenantID)
	}

	cached, err := cache.GetForecastSnapshot(context.Background(), "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d", "2026-04")
	if err != nil || cached == nil {
		t.Fatalf("expected cached forecast snapshot in Redis adapter, got err=%v", err)
	}
	if !cached.TotalProjectedOutflow.Equal(res.TotalProjectedOutflow) {
		t.Fatalf("cached total projected outflow mismatch: %s vs %s", cached.TotalProjectedOutflow, res.TotalProjectedOutflow)
	}

	// Reject blank or invalid tenant_id UUID
	_, _, err = consumer.ProcessMessagePayload(context.Background(), []byte(`{"tenant_id":"not-a-uuid","total_amount":"100"}`))
	assert.Error(t, err)
	_, _, err = consumer.ProcessMessagePayload(context.Background(), []byte(`{"tenant_id":"","total_amount":"100"}`))
	assert.Error(t, err)

	// Close nil reader
	err = consumer.Close()
	assert.NoError(t, err)

	// Invalid JSON payload
	_, _, err = consumer.ProcessMessagePayload(context.Background(), []byte("{invalid json"))
	assert.Error(t, err)

	// Consumer with brokers
	consumerWithBrokers := NewLedgerCommittedConsumer([]string{"localhost:9092"}, "grp-1", svc)
	require.NotNil(t, consumerWithBrokers)
	err = consumerWithBrokers.Close()
	assert.NoError(t, err)
}

func TestKafkaConsumer_SASLAndProcessMessage(t *testing.T) {
	t.Setenv("KAFKA_SASL_USERNAME", "user-test")
	t.Setenv("KAFKA_SASL_PASSWORD", "pass-test")
	t.Setenv("KAFKA_SASL_MECHANISM", "SCRAM-SHA-512")

	cache := redisadapter.NewResilientRedisCacheAdapter("")
	svc := service.NewForecastEngineService(cache)
	consumer := NewLedgerCommittedConsumer([]string{"localhost:9092"}, "grp-sasl", svc)
	require.NotNil(t, consumer)
	defer func() { _ = consumer.Close() }()

	res, _, err := consumer.ProcessMessage(context.Background(), kafkago.Message{
		Value: []byte(`{"tenant_id":"a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d","posting_date":"2026-04-10","total_amount":"100.00","direction":"DEBIT","metadata":{"traceparent":"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d", res.TenantID)
}
