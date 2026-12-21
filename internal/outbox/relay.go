package outbox

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// advisoryLockID identifies the relay among users of advisory locks in the
// service's database. Its value is arbitrary but must never change.
const advisoryLockID = 7_305_811

const (
	initialBackoff  = 100 * time.Millisecond
	cleanupBatch    = 1000
	cleanupDeadline = 10 * time.Second
	databaseTimeout = 5 * time.Second
)

// Publisher hands events over to a message broker.
type Publisher interface {
	// Publish returns nil only once the broker has durably accepted the whole
	// batch. On error any part of the batch may have been accepted; the relay
	// then repeats all of it. Events of one aggregate must keep their order.
	Publish(ctx context.Context, batch []Event) error
}

// Config tunes a Relay. Start from [DefaultConfig]; every field is required.
type Config struct {
	BatchSize    int
	PollInterval time.Duration
	// PublishTimeout bounds the wait for the broker. A batch, and with it the
	// open transaction and shutdown, takes at most databaseTimeout longer.
	PublishTimeout time.Duration
	MaxBackoff     time.Duration
	// Retention is how long published events are kept for investigation.
	Retention       time.Duration
	CleanupInterval time.Duration
}

func DefaultConfig() Config {
	return Config{
		BatchSize:       100,
		PollInterval:    500 * time.Millisecond,
		PublishTimeout:  10 * time.Second,
		MaxBackoff:      30 * time.Second,
		Retention:       24 * time.Hour,
		CleanupInterval: time.Minute,
	}
}

// Relay publishes recorded events. Any number of replicas may run against one
// database: a lock lets one publish at a time, the rest stand by.
//
// An event that cannot be published blocks the ones behind it, because skipping
// it would break ordering. Alert on outbox_oldest_pending_event_age_seconds.
type Relay struct {
	pool      *pgxpool.Pool
	publisher Publisher
	cfg       Config
	published prometheus.Counter
	failures  prometheus.Counter
}

// NewRelay registers the relay's metrics with registry.
func NewRelay(pool *pgxpool.Pool, publisher Publisher, cfg Config, registry prometheus.Registerer) *Relay {
	r := &Relay{
		pool:      pool,
		publisher: publisher,
		cfg:       cfg,
		published: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "outbox_published_events_total",
			Help: "Events accepted by the broker and marked published.",
		}),
		failures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "outbox_failed_batches_total",
			Help: "Failed attempts to read, publish or mark a batch; each is repeated.",
		}),
	}
	registry.MustRegister(r.published, r.failures, newBacklogCollector(pool))
	return r
}

// Run publishes events until ctx is cancelled and the batch in flight, if any,
// is finished. Failures are logged and retried, never returned.
func (r *Relay) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { r.publishLoop(ctx) })
	wg.Go(func() { r.cleanupLoop(ctx) })
	wg.Wait()
}

func (r *Relay) publishLoop(ctx context.Context) {
	backoff := initialBackoff
	for ctx.Err() == nil {
		n, err := r.publishBatch(ctx)
		switch {
		case err != nil:
			r.failures.Inc()
			slog.ErrorContext(ctx, "outbox batch failed, will retry", "error", err)
			backoff = min(backoff, r.cfg.MaxBackoff)
			// Jitter keeps replicas from retrying in lockstep.
			sleep(ctx, backoff/2+rand.N(backoff/2))
			backoff *= 2
		case n == r.cfg.BatchSize:
			backoff = initialBackoff // more events are probably waiting
		default:
			backoff = initialBackoff
			sleep(ctx, r.cfg.PollInterval)
		}
	}
}

// publishBatch publishes the oldest pending events and returns their number,
// which is zero if another replica is publishing.
//
// The lock lives as long as the transaction. If the database connection breaks
// mid-publication, or the broker acts on a request after we gave up waiting, the
// batch may be published again before the first attempt lands: consumers must
// tolerate repeated events and events older than the ones they have seen.
func (r *Relay) publishBatch(ctx context.Context) (int, error) {
	// Abandoning a batch halfway on shutdown would only cause duplicates.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.PublishTimeout+databaseTimeout)
	defer cancel()

	var published int
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", advisoryLockID).Scan(&locked); err != nil {
			return fmt.Errorf("lock outbox: %w", err)
		}
		if !locked {
			return nil
		}

		ids, batch, err := readPending(ctx, tx, r.cfg.BatchSize)
		if err != nil {
			return fmt.Errorf("read outbox: %w", err)
		}
		if len(batch) == 0 {
			return nil
		}
		// Its own deadline leaves time to record a success that came late.
		publishCtx, cancel := context.WithTimeout(ctx, r.cfg.PublishTimeout)
		defer cancel()
		if err := r.publisher.Publish(publishCtx, batch); err != nil {
			return fmt.Errorf("publish: %w", err)
		}
		if _, err := tx.Exec(ctx, "UPDATE outbox SET published_at = clock_timestamp() WHERE id = ANY($1)", ids); err != nil {
			return fmt.Errorf("mark published: %w", err)
		}
		published = len(batch)
		return nil
	})
	if err != nil {
		return 0, err
	}
	r.published.Add(float64(published))
	return published, nil
}

func readPending(ctx context.Context, tx pgx.Tx, limit int) (ids []int64, batch []Event, err error) {
	rows, err := tx.Query(ctx, `
		SELECT id, event_id, aggregate_id, event_type, payload, trace_context
		FROM outbox
		WHERE published_at IS NULL
		ORDER BY id
		LIMIT $1`, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id int64
			e  Event
		)
		if err := rows.Scan(&id, &e.ID, &e.AggregateID, &e.Type, &e.Payload, &e.TraceContext); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		batch = append(batch, e)
	}
	return ids, batch, rows.Err()
}

func (r *Relay) cleanupLoop(ctx context.Context) {
	for ctx.Err() == nil {
		if err := r.deleteExpired(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "outbox cleanup failed, will retry", "error", err)
		}
		sleep(ctx, r.cfg.CleanupInterval)
	}
}

// deleteExpired works in small batches to keep locks and WAL bursts short.
func (r *Relay) deleteExpired(ctx context.Context) error {
	for {
		batchCtx, cancel := context.WithTimeout(ctx, cleanupDeadline)
		tag, err := r.pool.Exec(batchCtx, `
			DELETE FROM outbox WHERE id IN (
				SELECT id FROM outbox
				WHERE published_at < now() - make_interval(secs => $1)
				LIMIT $2
				FOR UPDATE SKIP LOCKED)`,
			r.cfg.Retention.Seconds(), cleanupBatch)
		cancel()
		if err != nil {
			return err
		}
		if tag.RowsAffected() < cleanupBatch {
			return nil
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
