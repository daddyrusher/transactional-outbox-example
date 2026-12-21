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

	var pending, age float64
	err := c.pool.QueryRow(ctx, `
		SELECT count(*)::float8, coalesce(extract(epoch FROM now() - min(created_at)), 0)::float8
		FROM outbox WHERE published_at IS NULL`).Scan(&pending, &age)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(pendingDesc, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, pending)
	ch <- prometheus.MustNewConstMetric(oldestAgeDesc, prometheus.GaugeValue, max(age, 0))
}
