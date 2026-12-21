package processor_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/processor"
	"github.com/daddyrusher/transactional-outbox-example/internal/testkit"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

func lifecycle() (created, cancelled orderevent.Event) {
	created = orderevent.Event{
		ID: uuid.New(), Type: orderevent.Created, OccurredAt: time.Now(),
		OrderID: uuid.New(), CustomerID: "alice", TotalCents: 1500, Status: "created", Version: 1,
	}
	cancelled = created
	cancelled.ID, cancelled.Type, cancelled.Status, cancelled.Version = uuid.New(), orderevent.Cancelled, "cancelled", 2
	return created, cancelled
}

func apply(t *testing.T, p *processor.Projection, e orderevent.Event) (applied bool) {
	t.Helper()
	applied, err := p.Apply(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	return applied
}

func orderStatus(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(), "SELECT status FROM order_view WHERE order_id = $1", id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func eventCount(t *testing.T, pool *pgxpool.Pool, eventType string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(), "SELECT coalesce(sum(events), 0)::int FROM order_stats WHERE event_type = $1", eventType).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestProjectionFollowsOrder(t *testing.T) {
	t.Parallel()
	pool := testkit.Postgres(t, migrations.Processor())
	p := processor.NewProjection(pool)
	created, cancelled := lifecycle()

	apply(t, p, created)
	if got := orderStatus(t, pool, created.OrderID); got != "created" {
		t.Errorf("status = %q, want created", got)
	}
	apply(t, p, cancelled)
	if got := orderStatus(t, pool, created.OrderID); got != "cancelled" {
		t.Errorf("status = %q, want cancelled", got)
	}
}

func TestRepeatedEventHasNoFurtherEffect(t *testing.T) {
	t.Parallel()
	pool := testkit.Postgres(t, migrations.Processor())
	p := processor.NewProjection(pool)
	created, _ := lifecycle()

	if !apply(t, p, created) {
		t.Error("the first delivery was not applied")
	}
	if apply(t, p, created) {
		t.Error("the repeated delivery was applied")
	}
	if n := eventCount(t, pool, "OrderCreated"); n != 1 {
		t.Errorf("counted %d times, want 1", n)
	}
}

func TestLateEventDoesNotRevertOrder(t *testing.T) {
	t.Parallel()
	pool := testkit.Postgres(t, migrations.Processor())
	p := processor.NewProjection(pool)
	created, cancelled := lifecycle()

	apply(t, p, cancelled)
	apply(t, p, created)

	if got := orderStatus(t, pool, created.OrderID); got != "cancelled" {
		t.Errorf("status = %q, want cancelled", got)
	}
	if n := eventCount(t, pool, "OrderCreated"); n != 1 {
		t.Errorf("late event counted %d times, want 1", n)
	}
}

func TestFrozenConsumerDoesNotBlockTheNextOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := testkit.Postgres(t, migrations.Processor())
	created, _ := lifecycle()
	frozen, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = frozen.Rollback(ctx) }()
	if _, err := frozen.Exec(ctx, "INSERT INTO inbox (event_id) VALUES ($1)", created.ID); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	applied, err := processor.NewProjection(pool).Apply(ctx, created)

	if err != nil || !applied {
		t.Errorf("applied = %v, err = %v; want the event applied", applied, err)
	}
}

func TestFailedEventCanBeAppliedLater(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := testkit.Postgres(t, migrations.Processor())
	p := processor.NewProjection(pool)
	created, _ := lifecycle()
	if _, err := pool.Exec(ctx, "ALTER TABLE order_stats ADD CONSTRAINT broken CHECK (false)"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Apply(ctx, created); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := pool.Exec(ctx, "ALTER TABLE order_stats DROP CONSTRAINT broken"); err != nil {
		t.Fatal(err)
	}

	if !apply(t, p, created) {
		t.Error("the event was remembered as processed although its effects were rolled back")
	}
}
