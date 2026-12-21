package processor

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/codes"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
)

const (
	maxPollRecords = 100
	attemptTimeout = 10 * time.Second
	commitTimeout  = 5 * time.Second
	initialBackoff = 100 * time.Millisecond
	maxBackoff     = 10 * time.Second
)

// Consumer feeds events from Kafka to a Projection. An offset is committed only
// after the event's effects are, so a crash leads to redelivery, never to loss.
type Consumer struct {
	kafka      *platform.Kafka
	topic      string
	projection *Projection
	messages   *prometheus.CounterVec
	retries    prometheus.Counter
}

// NewConsumer joins the consumer group. A new group starts from the oldest event.
func NewConsumer(brokers []string, group, topic string, projection *Projection, registry prometheus.Registerer) (*Consumer, error) {
	kafka, err := platform.NewKafka(brokers,
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		// Keep partitions until the polled records are processed and committed.
		kgo.BlockRebalanceOnPoll(),
	)
	if err != nil {
		return nil, err
	}
	c := &Consumer{
		kafka:      kafka,
		topic:      topic,
		projection: projection,
		messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "processor_messages_total",
			Help: "Messages handled, by result: applied, duplicate or dead_letter.",
		}, []string{"result"}),
		retries: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "processor_retries_total",
			Help: "Failed attempts to handle a message.",
		}),
	}
	for _, result := range []string{"applied", "duplicate", "dead_letter"} {
		c.messages.WithLabelValues(result) // export zeros, so that rates have a start
	}
	registry.MustRegister(c.messages, c.retries)
	return c, nil
}

// Run consumes until ctx is cancelled, then leaves the group.
func (c *Consumer) Run(ctx context.Context) {
	defer c.kafka.CloseAllowingRebalance()
	for ctx.Err() == nil {
		fetches := c.kafka.PollRecords(ctx, maxPollRecords)
		if ctx.Err() != nil {
			return
		}
		fetches.EachError(func(topic string, partition int32, err error) {
			slog.ErrorContext(ctx, "fetch failed", "topic", topic, "partition", partition, "error", err)
		})

		var handled []*kgo.Record
		for _, record := range fetches.Records() {
			if !c.handle(ctx, record) {
				break
			}
			handled = append(handled, record)
		}
		c.commit(ctx, handled)
		c.kafka.AllowRebalance()
	}
}

// handle retries until the record is dealt with: moving on would lose the event
// or break ordering. It returns false if ctx was cancelled first.
func (c *Consumer) handle(ctx context.Context, record *kgo.Record) bool {
	spanCtx, span := c.kafka.Tracer.WithProcessSpan(record)
	defer span.End()

	backoff := initialBackoff
	for ctx.Err() == nil {
		// The span lives in the record's context, cancellation in ctx.
		attemptCtx, cancel := context.WithTimeout(spanCtx, attemptTimeout)
		stop := context.AfterFunc(ctx, cancel)
		result, err := c.attempt(attemptCtx, record)
		stop()
		cancel()
		if err == nil {
			c.messages.WithLabelValues(result).Inc()
			return true
		}
		if ctx.Err() != nil {
			break
		}

		c.retries.Inc()
		span.RecordError(err)
		slog.ErrorContext(ctx, "message failed, will retry",
			"partition", record.Partition, "offset", record.Offset, "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(backoff/2 + rand.N(backoff/2)):
		}
		backoff = min(backoff*2, maxBackoff)
	}
	span.SetStatus(codes.Error, "interrupted by shutdown")
	return false
}

func (c *Consumer) attempt(ctx context.Context, record *kgo.Record) (result string, err error) {
	event, err := orderevent.Decode(record.Value)
	if err != nil {
		slog.WarnContext(ctx, "unreadable message goes to the dead letter topic",
			"partition", record.Partition, "offset", record.Offset, "error", err)
		return "dead_letter", c.deadLetter(ctx, record, err)
	}
	applied, err := c.projection.Apply(ctx, event)
	if err != nil {
		return "", err
	}
	if !applied {
		return "duplicate", nil
	}
	return "applied", nil
}

func (c *Consumer) deadLetter(ctx context.Context, record *kgo.Record, reason error) error {
	return c.kafka.ProduceSync(ctx, &kgo.Record{
		Topic: orderevent.DeadLetterTopic(c.topic),
		Key:   record.Key,
		Value: record.Value,
		Headers: []kgo.RecordHeader{
			{Key: "error", Value: []byte(reason.Error())},
		},
	}).FirstErr()
}

// commit failures are not fatal: the records will be redelivered and the inbox
// will recognise them.
func (c *Consumer) commit(ctx context.Context, records []*kgo.Record) {
	if len(records) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitTimeout)
	defer cancel()
	if err := c.kafka.CommitRecords(ctx, records...); err != nil {
		slog.ErrorContext(ctx, "offset commit failed", "error", err)
	}
}
