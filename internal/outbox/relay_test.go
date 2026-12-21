package outbox_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/daddyrusher/transactional-outbox-example/internal/outbox"
	"github.com/daddyrusher/transactional-outbox-example/internal/testkit"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

// broker is an in-memory Publisher whose failures a test controls.
type broker struct {
	mu        sync.Mutex
	fail      func(batch []outbox.Event) (accepted int, err error)
	delay     time.Duration
	accepted  []uuid.UUID
	attempts  int
	active    int
	maxActive int
}

func (b *broker) Publish(_ context.Context, batch []outbox.Event) error {
	b.mu.Lock()
	b.attempts++
	b.active++
	b.maxActive = max(b.maxActive, b.active)
	accepted, err := len(batch), error(nil)
	if b.fail != nil {
		accepted, err = b.fail(batch)
	}
	for _, e := range batch[:accepted] {
		b.accepted = append(b.accepted, e.ID)
	}
	b.mu.Unlock()

	time.Sleep(b.delay)

	b.mu.Lock()
	b.active--
	b.mu.Unlock()
	return err
}

func (b *broker) setFail(fail func([]outbox.Event) (int, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail = fail
}

func (b *broker) received() []uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.accepted)
}

func (b *broker) stats() (attempts, maxActive int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.attempts, b.maxActive
}

var testConfig = outbox.Config{
	BatchSize:       3,
	PollInterval:    5 * time.Millisecond,
	PublishTimeout:  5 * time.Second,
	MaxBackoff:      20 * time.Millisecond,
	Retention:       time.Hour,
	CleanupInterval: 10 * time.Millisecond,
}

func startRelay(t *testing.T, pool *pgxpool.Pool, p outbox.Publisher, cfg outbox.Config) (stop func()) {
	t.Helper()
	return testkit.Start(t, outbox.NewRelay(pool, p, cfg, prometheus.NewRegistry()).Run)
}

func appendEvents(t *testing.T, pool *pgxpool.Pool, n int) []uuid.UUID {
	t.Helper()
	ctx := context.Background()
	aggregate := uuid.New()
	var ids []uuid.UUID
	for range n {
		id := uuid.New()
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return outbox.Append(ctx, tx, outbox.Event{ID: id, AggregateID: aggregate, Type: "Tested", Payload: []byte(`{}`)})
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func countRows(t *testing.T, pool *pgxpool.Pool, where string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM outbox WHERE "+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRelayPublishesEveryEventOnceInOrder(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{}
	want := appendEvents(t, pool, 10)

	startRelay(t, pool, b, testConfig)

	testkit.Eventually(t, "all events are marked published", func() bool { return countRows(t, pool, "published_at IS NULL") == 0 })
	if got := b.received(); !slices.Equal(got, want) {
		t.Errorf("published %v, want %v", got, want)
	}
}

func TestRelayLosesNothingWhileBrokerIsDown(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{}
	b.setFail(func([]outbox.Event) (int, error) { return 0, errors.New("broker is down") })
	want := appendEvents(t, pool, 5)
	startRelay(t, pool, b, testConfig)
	testkit.Eventually(t, "publication was retried", func() bool { n, _ := b.stats(); return n >= 3 })
	if n := countRows(t, pool, "published_at IS NOT NULL"); n != 0 {
		t.Fatalf("%d events marked published while the broker was down", n)
	}

	b.setFail(nil)

	testkit.Eventually(t, "all events are marked published", func() bool { return countRows(t, pool, "published_at IS NULL") == 0 })
	if got := b.received(); !slices.Equal(got, want) {
		t.Errorf("published %v, want %v", got, want)
	}
}

func TestPartlyAcceptedBatchIsRepeatedInOrder(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{}
	failed := false
	b.setFail(func(batch []outbox.Event) (int, error) {
		if failed {
			return len(batch), nil
		}
		failed = true
		return 1, errors.New("connection lost after the first event")
	})
	ids := appendEvents(t, pool, 3)

	startRelay(t, pool, b, testConfig)

	testkit.Eventually(t, "all events are marked published", func() bool { return countRows(t, pool, "published_at IS NULL") == 0 })
	want := []uuid.UUID{ids[0], ids[0], ids[1], ids[2]}
	if got := b.received(); !slices.Equal(got, want) {
		t.Errorf("published %v, want %v", got, want)
	}
}

func TestOnlyOneReplicaPublishesAtATime(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{delay: 10 * time.Millisecond}
	want := appendEvents(t, pool, 30)

	for range 3 {
		startRelay(t, pool, b, testConfig)
	}

	testkit.Eventually(t, "all events are marked published", func() bool { return countRows(t, pool, "published_at IS NULL") == 0 })
	if _, maxActive := b.stats(); maxActive != 1 {
		t.Errorf("%d replicas published concurrently", maxActive)
	}
	if got := b.received(); !slices.Equal(got, want) {
		t.Errorf("published %v, want %v", got, want)
	}
}

func TestStandbyTakesOverWhenActiveReplicaStops(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{}
	stopFirst := startRelay(t, pool, b, testConfig)
	startRelay(t, pool, b, testConfig)
	first := appendEvents(t, pool, 1)
	testkit.Eventually(t, "the first event is published", func() bool { return len(b.received()) == 1 })

	stopFirst()
	second := appendEvents(t, pool, 1)

	testkit.Eventually(t, "the second event is published", func() bool { return len(b.received()) == 2 })
	if got := b.received(); !slices.Equal(got, append(first, second...)) {
		t.Errorf("published %v", got)
	}
}

// A frozen process or a vanished host leaves its database session open: as far
// as Postgres can tell, the replica is just slow.
func TestStandbyTakesOverFromFrozenReplica(t *testing.T) {
	t.Parallel()
	pool, frozen, healthy := testkit.Postgres(t, migrations.Orders()), &broker{}, &broker{}
	thaw := make(chan struct{})
	frozen.setFail(func([]outbox.Event) (int, error) { <-thaw; return 0, errors.New("thawed") })
	cfg := testConfig
	cfg.PublishTimeout = 100 * time.Millisecond
	want := appendEvents(t, pool, 1)
	startRelay(t, pool, frozen, cfg)
	t.Cleanup(func() { close(thaw) }) // runs before the relay is stopped
	testkit.Eventually(t, "the first replica holds the lock", func() bool {
		var held bool
		if err := pool.QueryRow(context.Background(), `
			SELECT EXISTS (SELECT FROM pg_locks l JOIN pg_stat_activity a USING (pid)
				WHERE l.locktype = 'advisory' AND a.datname = current_database() AND a.state = 'idle in transaction')`).Scan(&held); err != nil {
			t.Fatal(err)
		}
		return held
	})

	startRelay(t, pool, healthy, cfg)

	testkit.Eventually(t, "the standby publishes the event", func() bool { return slices.Equal(healthy.received(), want) })
}

func TestStoppingRelayFinishesTheBatchInFlight(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{delay: 200 * time.Millisecond}
	appendEvents(t, pool, 1)
	stop := startRelay(t, pool, b, testConfig)
	testkit.Eventually(t, "publication has started", func() bool { return len(b.received()) == 1 })

	stop()

	if n := countRows(t, pool, "published_at IS NOT NULL"); n != 1 {
		t.Error("the event was published but not marked, so it will be published again")
	}
}

func TestSlowlyAcceptedBatchIsNotRepeated(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{delay: 300 * time.Millisecond}
	cfg := testConfig
	cfg.PublishTimeout = 100 * time.Millisecond // the broker answers late, but it does accept
	appendEvents(t, pool, 1)

	startRelay(t, pool, b, cfg)

	testkit.Eventually(t, "the event is marked published", func() bool { return countRows(t, pool, "published_at IS NULL") == 0 })
	if n := len(b.received()); n != 1 {
		t.Errorf("published %d times, want 1", n)
	}
}

func TestLosingDatabaseMidPublicationRepeatsTheBatch(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{}
	severed := false
	b.setFail(func(batch []outbox.Event) (int, error) {
		if !severed {
			severed = true
			_, err := pool.Exec(context.Background(), `
				SELECT pg_terminate_backend(pid) FROM pg_locks
				WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
			if err != nil {
				t.Error(err)
			}
		}
		return len(batch), nil
	})
	ids := appendEvents(t, pool, 2)

	startRelay(t, pool, b, testConfig)

	testkit.Eventually(t, "all events are marked published", func() bool { return countRows(t, pool, "published_at IS NULL") == 0 })
	if got, want := b.received(), slices.Concat(ids, ids); !slices.Equal(got, want) {
		t.Errorf("published %v, want %v", got, want)
	}
}

func TestOnlyExpiredPublishedEventsAreDeleted(t *testing.T) {
	t.Parallel()
	pool, b := testkit.Postgres(t, migrations.Orders()), &broker{}
	b.setFail(func([]outbox.Event) (int, error) { return 0, errors.New("broker is down") })
	appendEvents(t, pool, 9)
	_, err := pool.Exec(context.Background(), `
		UPDATE outbox SET
			created_at = now() - interval '3 hours',
			published_at = CASE WHEN id <= 7 THEN now() - interval '2 hours' WHEN id = 8 THEN now() END`)
	if err != nil {
		t.Fatal(err)
	}

	startRelay(t, pool, b, testConfig)

	testkit.Eventually(t, "expired events are deleted", func() bool { return countRows(t, pool, "id <= 7") == 0 })
	if n := countRows(t, pool, "id > 7"); n != 2 {
		t.Errorf("%d recent or unpublished events left, want 2", n)
	}
}
