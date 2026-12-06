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
	msg := kafkago.Message{
		Headers: []kafkago.Header{{Key: "traceparent", Value: []byte(tpHdr)}},
		Value:   []byte(`{"tenant_id":"t1","metadata":{"trace_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`),
	}
	ctx := ContextFromMessage(context.Background(), msg)
	assert.Equal(t, tpHdr, observability.TraceparentFromContext(ctx))
	assert.Equal(t, "t1", observability.TenantIDFromContext(ctx))
}

func TestContextFromMessage_MetadataTraceID(t *testing.T) {
	t.Parallel()
	msg := kafkago.Message{Value: []byte(`{"tenant_id":"t2","metadata":{"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"}}`)}
	ctx := ContextFromMessage(context.Background(), msg)
	assert.Contains(t, observability.TraceparentFromContext(ctx), "-4bf92f3577b34da6a3ce929d0e0e4736-")
}

func TestContextFromMessage_GeneratesWhenAbsentOrMalformed(t *testing.T) {
	t.Parallel()
	ctx := ContextFromMessage(context.Background(), kafkago.Message{Value: []byte(`not json`)})
	assert.Len(t, observability.TraceparentFromContext(ctx), 55)
	assert.Empty(t, observability.TenantIDFromContext(ctx))
}
