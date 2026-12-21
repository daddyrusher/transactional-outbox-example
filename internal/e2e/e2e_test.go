// Package e2e tests the whole path of an order event: HTTP, Postgres, relay,
// Kafka, consumer, Postgres. Tests share a broker that one of them pauses, so
// they do not run in parallel.
package e2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/daddyrusher/transactional-outbox-example/internal/auth"
	"github.com/daddyrusher/transactional-outbox-example/internal/order"
	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/outbox"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/internal/processor"
	"github.com/daddyrusher/transactional-outbox-example/internal/testkit"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

type system struct {
	broker *testkit.Broker
	topic  string
	api    http.Handler
	view   *pgxpool.Pool

	stopConsumer    func()
	consumerMetrics *prometheus.Registry // of the consumer started last
}

func startSystem(t *testing.T) *system {
	t.Helper()
	broker := testkit.Kafka(t)
	s := &system{broker: broker, topic: broker.CreateTopic(t), view: testkit.Postgres(t, migrations.Processor())}

	orders := testkit.Postgres(t, migrations.Orders())
	mux := http.NewServeMux()
	order.NewService(orders).RegisterRoutes(mux)
	s.api = mux

	kafka, err := platform.NewKafka(platform.KafkaConfig{Brokers: []string{broker.Addr}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kafka.Close)
	cfg := outbox.DefaultConfig()
	cfg.PollInterval, cfg.PublishTimeout, cfg.MaxBackoff = 20*time.Millisecond, 2*time.Second, 200*time.Millisecond
	relay := outbox.NewRelay(orders, outbox.NewKafkaPublisher(kafka.Client, s.topic), cfg, prometheus.NewRegistry())
	testkit.Start(t, relay.Run)
	s.startConsumer(t, "main")
	return s
}

func (s *system) startConsumer(t *testing.T, group string) {
	t.Helper()
	s.consumerMetrics = prometheus.NewRegistry()
	consumer, err := processor.NewConsumer(platform.KafkaConfig{Brokers: []string{s.broker.Addr}}, group+"-"+s.topic, s.topic,
		processor.NewProjection(s.view), s.consumerMetrics)
	if err != nil {
		t.Fatal(err)
	}
	s.stopConsumer = testkit.Start(t, consumer.Run)
}

func (s *system) post(ctx context.Context, t *testing.T, path, body string) (id string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(auth.WithCustomerID(ctx, "alice"), http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Idempotency-Key", rand.Text())
	s.api.ServeHTTP(rec, req)
	if rec.Code >= 300 {
		t.Fatalf("POST %s: %d %s", path, rec.Code, rec.Body)
	}
	var o struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil {
		t.Fatal(err)
	}
	return o.ID
}

func (s *system) createOrder(t *testing.T) string {
	t.Helper()
	return s.post(t.Context(), t, "/orders", `{"total_cents":1500}`)
}

func (s *system) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.view.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestOrdersReachTheProjectionInFinalState(t *testing.T) {
	s := startSystem(t)
	const orders = 20
	for range orders {
		id := s.createOrder(t)
		s.post(t.Context(), t, "/orders/"+id+"/cancel", "")
	}

	testkit.Eventually(t, "every event is processed", func() bool { return s.count(t, "SELECT count(*) FROM inbox") == 2*orders })
	if n := s.count(t, "SELECT count(*) FROM order_view WHERE status = 'cancelled' AND version = 2"); n != orders {
		t.Errorf("%d orders are cancelled, want %d", n, orders)
	}
}

// The projection would hide a wrong order behind its version check, so this
// test reads the topic itself.
func TestTopicKeepsTheOrderOfEachOrdersEvents(t *testing.T) {
	s := startSystem(t)
	const orders = 20
	for range orders {
		id := s.createOrder(t)
		s.post(t.Context(), t, "/orders/"+id+"/cancel", "")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := kgo.NewClient(kgo.SeedBrokers(s.broker.Addr), kgo.ConsumeTopics(s.topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	last := map[string]int32{}
	seen := map[uuid.UUID]bool{} // an event may be published again, that is not a wrong order
	for len(seen) < 2*orders {
		fetches := client.PollFetches(ctx)
		if err := fetches.Err0(); err != nil {
			t.Fatalf("read topic: %v", err)
		}
		for _, r := range fetches.Records() {
			e, err := orderevent.Decode(r.Value)
			if err != nil {
				t.Fatal(err)
			}
			if seen[e.ID] {
				continue
			}
			seen[e.ID] = true
			if e.Version != last[string(r.Key)]+1 {
				t.Errorf("order %s: version %d follows %d", r.Key, e.Version, last[string(r.Key)])
			}
			last[string(r.Key)] = e.Version
		}
	}
}

func TestOrdersAcceptedDuringKafkaOutageAreDelivered(t *testing.T) {
	s := startSystem(t)
	before := s.createOrder(t)
	testkit.Eventually(t, "the system works", func() bool {
		return s.count(t, "SELECT count(*) FROM order_view WHERE order_id = $1", before) == 1
	})

	s.broker.Pause(t)
	resumed := false
	defer func() {
		if !resumed {
			s.broker.Resume(t)
		}
	}()
	for range 5 {
		s.createOrder(t)
	}
	time.Sleep(3 * time.Second) // longer than the publish timeout: publication fails at least once
	if n := s.count(t, "SELECT count(*) FROM order_view"); n != 1 {
		t.Fatalf("%d orders delivered during the outage, want 1", n)
	}
	s.broker.Resume(t)
	resumed = true

	testkit.Eventually(t, "every order is delivered", func() bool { return s.count(t, "SELECT count(*) FROM order_view") == 6 })
	if n := s.count(t, "SELECT events::int FROM order_stats WHERE event_type = 'OrderCreated'"); n != 6 {
		t.Errorf("counted %d created orders, want 6", n)
	}
}

// The broker stops answering after a connection is up, the case in which a
// client is most tempted to wait forever: the lock must still be released.
func TestPublishingToFrozenBrokerTimesOut(t *testing.T) {
	broker := testkit.Kafka(t)
	topic := broker.CreateTopic(t)
	kafka, err := platform.NewKafka(platform.KafkaConfig{Brokers: []string{broker.Addr}})
	if err != nil {
		t.Fatal(err)
	}
	defer kafka.Close()
	publisher := outbox.NewKafkaPublisher(kafka.Client, topic)
	publish := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		return publisher.Publish(ctx, []outbox.Event{{ID: uuid.New(), AggregateID: uuid.New(), Payload: []byte(`{}`)}})
	}
	if err := publish(10 * time.Second); err != nil {
		t.Fatal(err)
	}

	broker.Pause(t)
	result := make(chan error, 1)
	go func() { result <- publish(time.Second) }()
	select {
	case err = <-result:
	case <-time.After(5 * time.Second):
		err = nil
		t.Error("publishing outlived its deadline")
	}
	broker.Resume(t)
	if !t.Failed() && err == nil {
		t.Error("publishing to a frozen broker succeeded")
	}

	if err := publish(20 * time.Second); err != nil {
		t.Errorf("publishing after recovery: %v", err)
	}
}

func TestUnreadableMessageDoesNotBlockTheOnesBehindIt(t *testing.T) {
	s := startSystem(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := kgo.NewClient(kgo.SeedBrokers(s.broker.Addr), kgo.RecordPartitioner(kgo.ManualPartitioner()),
		kgo.ConsumeTopics(orderevent.DeadLetterTopic(s.topic)), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for partition := range int32(3) {
		if err := client.ProduceSync(ctx, &kgo.Record{Topic: s.topic, Partition: partition, Value: []byte("garbage")}).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}

	id := s.createOrder(t)

	testkit.Eventually(t, "the order behind the garbage is delivered", func() bool {
		return s.count(t, "SELECT count(*) FROM order_view WHERE order_id = $1", id) == 1
	})
	dead := 0
	for dead < 3 {
		fetches := client.PollFetches(ctx)
		if err := fetches.Err0(); err != nil {
			t.Fatalf("read dead letters: %v", err)
		}
		for _, r := range fetches.Records() {
			dead++
			if string(r.Value) != "garbage" {
				t.Errorf("dead letter = %q, want the original message", r.Value)
			}
		}
	}
}

func TestOffsetIsCommittedOnlyAfterTheEventIsApplied(t *testing.T) {
	s := startSystem(t)
	committed := func() int64 { return s.broker.Committed(t, "main-"+s.topic, s.topic) }
	s.createOrder(t)
	testkit.Eventually(t, "the first offset is committed", func() bool { return committed() == 1 })
	if _, err := s.view.Exec(t.Context(), "ALTER TABLE order_stats ADD CONSTRAINT broken CHECK (events < 2)"); err != nil {
		t.Fatal(err)
	}

	s.createOrder(t)

	testkit.Eventually(t, "the event has failed repeatedly", func() bool { return s.metric(t, "processor_retries_total", "") >= 3 })
	if n := committed(); n != 1 {
		t.Errorf("%d offsets committed while the second event is not applied, want 1", n)
	}
	if lag := s.metric(t, "processor_lag_messages", ""); lag != 1 {
		t.Errorf("lag = %d while one event is not applied, want 1", lag)
	}
	if _, err := s.view.Exec(t.Context(), "ALTER TABLE order_stats DROP CONSTRAINT broken"); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the event is applied and its offset committed", func() bool {
		return s.count(t, "SELECT count(*) FROM order_view") == 2 && committed() == 2
	})
}

func TestUnreadableMessageTooLargeForDeadLettersDoesNotBlock(t *testing.T) {
	s := startSystem(t)
	client, err := kgo.NewClient(kgo.SeedBrokers(s.broker.Addr), kgo.ProducerBatchMaxBytes(1_040_000),
		kgo.ProducerBatchCompression(kgo.NoCompression()))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	garbage := []byte(strings.Repeat("x", 1_020_000))
	if err := client.ProduceSync(t.Context(), &kgo.Record{Topic: s.topic, Value: garbage}).FirstErr(); err != nil {
		t.Fatal(err)
	}

	testkit.Eventually(t, "the message is set aside", func() bool { return s.metric(t, "processor_messages_total", "dead_letter") == 1 })
}

func TestConsumerResumesWhereItStopped(t *testing.T) {
	s := startSystem(t)
	first := s.createOrder(t)
	delivered := func(id string) func() bool {
		return func() bool { return s.count(t, "SELECT count(*) FROM order_view WHERE order_id = $1", id) == 1 }
	}
	testkit.Eventually(t, "the first order is delivered", delivered(first))

	s.stopConsumer()
	second := s.createOrder(t)
	s.startConsumer(t, "main")

	testkit.Eventually(t, "the order created meanwhile is delivered", delivered(second))
	if n := s.count(t, "SELECT events::int FROM order_stats WHERE event_type = 'OrderCreated'"); n != 2 {
		t.Errorf("counted %d created orders, want 2", n)
	}
}

// A new consumer group reads the topic from the start, as if the first consumer
// had crashed before committing any offset.
func TestRedeliveredTopicChangesNothing(t *testing.T) {
	s := startSystem(t)
	const orders = 5
	for range orders {
		s.createOrder(t)
	}
	testkit.Eventually(t, "every order is delivered", func() bool { return s.count(t, "SELECT count(*) FROM order_view") == orders })
	s.stopConsumer()

	s.startConsumer(t, "replay")

	testkit.Eventually(t, "every event is delivered again", func() bool { return s.metric(t, "processor_messages_total", "duplicate") >= orders })
	if n := s.count(t, "SELECT events::int FROM order_stats WHERE event_type = 'OrderCreated'"); n != orders {
		t.Errorf("counted %d created orders, want %d", n, orders)
	}
}

// metric reads a counter or gauge of the consumer; label is empty if it has none.
func (s *system) metric(t *testing.T, name, label string) int {
	t.Helper()
	// The lag is unknown until the group exists; the other metrics are returned.
	families, _ := s.consumerMetrics.Gather()
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			if family.GetName() == name && (label == "" || metric.GetLabel()[0].GetValue() == label) {
				return int(metric.GetCounter().GetValue() + metric.GetGauge().GetValue())
			}
		}
	}
	return 0
}

func TestTraceSpansTheOutbox(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	previousProvider, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})
	s := startSystem(t)

	ctx, request := provider.Tracer("test").Start(context.Background(), "request")
	s.post(ctx, t, "/orders", `{"total_cents":1500}`)
	request.End()

	inTrace := func(suffix string) bool {
		for _, span := range spans.Ended() {
			if span.SpanContext().TraceID() == request.SpanContext().TraceID() && strings.HasSuffix(span.Name(), suffix) {
				return true
			}
		}
		return false
	}
	testkit.Eventually(t, "the relay and the consumer join the request's trace", func() bool {
		return inTrace(" publish") && inTrace(" process")
	})
}
