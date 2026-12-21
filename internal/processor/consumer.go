package processor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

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

// Values of the "result" label.
const (
	resultApplied    = "applied"
	resultDuplicate  = "duplicate"
	resultDeadLetter = "dead_letter"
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
func NewConsumer(cfg platform.KafkaConfig, group, topic string, projection *Projection, registry prometheus.Registerer) (*Consumer, error) {
	kafka, err := platform.NewKafka(cfg,
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		// Keep partitions while processing. If that takes longer than the
		// group allows, they move on anyway and the inbox absorbs the repeats.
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
	for _, result := range []string{resultApplied, resultDuplicate, resultDeadLetter} {
		c.messages.WithLabelValues(result) // export zeros, so that rates have a start
	}
	registry.MustRegister(c.messages, c.retries, lagCollector{kadm.NewClient(kafka.Client), group})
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
	_, span := c.kafka.Tracer.WithProcessSpan(record)
	defer span.End()

	backoff := initialBackoff
	for ctx.Err() == nil {
		attemptCtx, cancel := context.WithTimeout(trace.ContextWithSpan(ctx, span), attemptTimeout)
		result, err := c.attempt(attemptCtx, record)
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
		platform.Sleep(ctx, backoff/2+rand.N(backoff/2))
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
		return resultDeadLetter, c.deadLetter(ctx, record, err)
	}
	applied, err := c.projection.Apply(ctx, event)
	if err != nil {
		return "", err
	}
	if !applied {
		return resultDuplicate, nil
	}
	return resultApplied, nil
}

// deadLetter sets the message aside together with where it came from and why.
func (c *Consumer) deadLetter(ctx context.Context, record *kgo.Record, reason error) error {
	origin := []kgo.RecordHeader{
		{Key: "dead_letter_partition", Value: []byte(strconv.Itoa(int(record.Partition)))},
		{Key: "dead_letter_offset", Value: []byte(strconv.FormatInt(record.Offset, 10))},
		{Key: "dead_letter_error", Value: []byte(fmt.Sprintf("%.500s", reason))},
	}
	err := c.kafka.ProduceSync(ctx, &kgo.Record{
		Topic:   orderevent.DeadLetterTopic(c.topic),
		Key:     record.Key,
		Value:   record.Value,
		Headers: slices.Concat(record.Headers, origin),
	}).FirstErr()
	if !errors.Is(err, kerr.MessageTooLarge) {
		return err
	}
	// Retrying would block the partition forever. The original can still be
	// read at the recorded offset until the topic's retention expires.
	return c.kafka.ProduceSync(ctx, &kgo.Record{
		Topic:   orderevent.DeadLetterTopic(c.topic),
		Headers: append(origin, kgo.RecordHeader{Key: "dead_letter_content", Value: []byte("omitted: too large")}),
	}).FirstErr()
}

// commit failures are not fatal: a later commit covers these records too, and if
// none follows, they are redelivered and the inbox recognises them.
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
