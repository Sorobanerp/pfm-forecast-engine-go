package kafka

import (
	"context"
	"testing"

	"github.com/dantas-pfm/pfm-forecast-engine-go/internal/observability"
	kafkago "github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
)

const tpHdr = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func TestContextFromMessage_TraceparentHeader(t *testing.T) {
	t.Parallel()
	const validUUID = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	msg := kafkago.Message{
		Headers: []kafkago.Header{{Key: "traceparent", Value: []byte(tpHdr)}},
		Value:   []byte(`{"tenant_id":"` + validUUID + `","metadata":{"trace_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`),
	}
	ctx := ContextFromMessage(context.Background(), msg)
	assert.Equal(t, tpHdr, observability.TraceparentFromContext(ctx))
	assert.Equal(t, validUUID, observability.TenantIDFromContext(ctx))
}

func TestContextFromMessage_MetadataTraceID(t *testing.T) {
	t.Parallel()
	msg := kafkago.Message{Value: []byte(`{"tenant_id":"not-a-uuid","metadata":{"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"}}`)}
	ctx := ContextFromMessage(context.Background(), msg)
	assert.Contains(t, observability.TraceparentFromContext(ctx), "-4bf92f3577b34da6a3ce929d0e0e4736-")
	assert.Empty(t, observability.TenantIDFromContext(ctx))
}

func TestContextFromMessage_GeneratesWhenAbsentOrMalformed(t *testing.T) {
	t.Parallel()
	ctx := ContextFromMessage(context.Background(), kafkago.Message{Value: []byte(`not json`)})
	assert.Len(t, observability.TraceparentFromContext(ctx), 55)
	assert.Empty(t, observability.TenantIDFromContext(ctx))
}
