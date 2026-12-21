package platform

import (
	"fmt"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/plugin/kotel"
)

// Kafka is a client that carries trace context in record headers.
type Kafka struct {
	*kgo.Client
	Tracer *kotel.Tracer
}

// NewKafka does not wait for the brokers: programs must start without them.
// Call it after [SetupTracing].
func NewKafka(brokers []string, opts ...kgo.Opt) (*Kafka, error) {
	tracer := kotel.NewTracer()
	client, err := kgo.NewClient(append([]kgo.Opt{
		kgo.SeedBrokers(brokers...),
		// Otherwise a request already sent to a broker that stopped answering
		// ignores its deadline. A request given up on may still take effect
		// later; consumers already tolerate such duplicates.
		kgo.AllowIdempotentProduceCancellation(),
		kgo.WithHooks(kotel.NewKotel(kotel.WithTracer(tracer)).Hooks()...),
	}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("create kafka client: %w", err)
	}
	return &Kafka{Client: client, Tracer: tracer}, nil
}
