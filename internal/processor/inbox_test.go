package processor_test

import (
	"context"
	"testing"
	"time"

	"github.com/daddyrusher/transactional-outbox-example/internal/processor"
	"github.com/daddyrusher/transactional-outbox-example/internal/testkit"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

func TestInboxForgetsOnlyExpiredEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := testkit.Postgres(t, migrations.Processor())
	p := processor.NewProjection(pool)
	expired, _ := lifecycle()
	recent, _ := lifecycle()
	apply(t, p, expired)
	apply(t, p, recent)
	if _, err := pool.Exec(ctx, "UPDATE inbox SET processed_at = now() - interval '2 hours' WHERE event_id = $1", expired.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE inbox SET processed_at = now() - interval '30 minutes' WHERE event_id = $1", recent.ID); err != nil {
		t.Fatal(err)
	}

	testkit.Start(t, func(ctx context.Context) { processor.CleanInbox(ctx, pool, time.Hour, 10*time.Millisecond) })

	testkit.Eventually(t, "the expired event is forgotten", func() bool {
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM inbox WHERE event_id = $1", expired.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 0
	})
	if apply(t, p, recent) {
		t.Error("a recent event was forgotten and applied twice")
	}
	if got := orderStatus(t, pool, expired.OrderID); got != "created" {
		t.Errorf("cleaning the inbox changed the order: status = %q", got)
	}
}
