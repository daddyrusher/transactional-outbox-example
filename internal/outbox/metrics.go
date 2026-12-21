package outbox

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	pendingDesc = prometheus.NewDesc("outbox_pending_events",
		"Events recorded but not yet published.", nil, nil)
	oldestAgeDesc = prometheus.NewDesc("outbox_oldest_pending_event_age_seconds",
		"Age of the oldest unpublished event, 0 if there is none.", nil, nil)
)

// backlogCollector measures the backlog at scrape time rather than in the relay
// loop, so the numbers stay truthful when the relay is stuck.
type backlogCollector struct{ pool *pgxpool.Pool }

func newBacklogCollector(pool *pgxpool.Pool) prometheus.Collector { return backlogCollector{pool} }

func (backlogCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- pendingDesc
	ch <- oldestAgeDesc
}

func (c backlogCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Two queries, so that a backlog too large to count in time cannot hide its
	// age, the metric the alert depends on: the age needs a single index lookup.
	c.collect(ctx, ch, oldestAgeDesc, `
		SELECT coalesce((
			SELECT greatest(extract(epoch FROM now() - created_at), 0)
			FROM outbox WHERE published_at IS NULL ORDER BY id LIMIT 1), 0)::float8`)
	c.collect(ctx, ch, pendingDesc, "SELECT count(*)::float8 FROM outbox WHERE published_at IS NULL")
}

func (c backlogCollector) collect(ctx context.Context, ch chan<- prometheus.Metric, desc *prometheus.Desc, query string) {
	var value float64
	if err := c.pool.QueryRow(ctx, query).Scan(&value); err != nil {
		ch <- prometheus.NewInvalidMetric(desc, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value)
}
