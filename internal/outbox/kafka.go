package outbox

import (
	"context"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
)

// KafkaPublisher publishes to one topic, keyed by aggregate ID: Kafka keeps the
// order of records with equal keys. It relies on the client's defaults of an
// idempotent producer and acknowledgement by all in-sync replicas.
type KafkaPublisher struct {
	client *kgo.Client
	topic  string
}

func NewKafkaPublisher(client *kgo.Client, topic string) *KafkaPublisher {
	return &KafkaPublisher{client: client, topic: topic}
}

func (p *KafkaPublisher) Publish(ctx context.Context, batch []Event) error {
	records := make([]*kgo.Record, len(batch))
	for i, e := range batch {
		records[i] = &kgo.Record{
			Topic: p.topic,
			Key:   []byte(e.AggregateID.String()),
			Value: e.Payload,
			// Each record continues the trace of the request that caused it.
			Context: otel.GetTextMapPropagator().Extract(ctx, e.TraceContext),
		}
	}
	return p.client.ProduceSync(ctx, records...).FirstErr()
}
