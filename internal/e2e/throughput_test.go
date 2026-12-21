package e2e

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/daddyrusher/transactional-outbox-example/internal/outbox"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/internal/testkit"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

// BenchmarkRelay measures how fast one relay drains a backlog into Kafka:
//
//	go test -run '^$' -bench Relay -benchtime 50000x ./internal/e2e
func BenchmarkRelay(b *testing.B) {
	broker := testkit.Kafka(b)
	topic := broker.CreateTopic(b)
	pool := testkit.Postgres(b, migrations.Orders())
	kafka, err := platform.NewKafka(platform.KafkaConfig{Brokers: []string{broker.Addr}})
	if err != nil {
		b.Fatal(err)
	}
	defer kafka.Close()
	_, err = pool.Exec(context.Background(), `
		INSERT INTO outbox (event_id, aggregate_id, event_type, payload)
		SELECT gen_random_uuid(), gen_random_uuid(), 'OrderCreated',
			jsonb_build_object('event_id', gen_random_uuid(), 'order_id', gen_random_uuid(), 'customer_id', repeat('a', 36),
				'total_cents', 1500, 'status', 'created', 'version', 1, 'occurred_at', now())
		FROM generate_series(1, $1)`, b.N)
	if err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	testkit.Start(b, outbox.NewRelay(pool, outbox.NewKafkaPublisher(kafka.Client, topic), outbox.DefaultConfig(), prometheus.NewRegistry()).Run)
	testkit.Eventually(b, "the backlog is drained", func() bool {
		var drained bool
		if err := pool.QueryRow(context.Background(), "SELECT NOT EXISTS (SELECT FROM outbox WHERE published_at IS NULL)").Scan(&drained); err != nil {
			b.Fatal(err)
		}
		return drained
	})
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "events/s")
}
