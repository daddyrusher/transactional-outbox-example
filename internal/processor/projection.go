// Package processor maintains a view of orders from order events.
package processor

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
)

// Projection applies order events to the processor's database.
type Projection struct {
	pool *pgxpool.Pool
}

func NewProjection(pool *pgxpool.Pool) *Projection {
	return &Projection{pool: pool}
}

// Apply applies the effects of e exactly once, however often it is delivered,
// and reports whether this call was the one. After an error it is
// safe to call it again.
//
// Two guards cover two different problems. The inbox stops repeated events. The
// version stops a late event, seen for the first time, from reverting the order
// to an older state.
func (p *Projection) Apply(ctx context.Context, e orderevent.Event) (applied bool, err error) {
	err = pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "INSERT INTO inbox (event_id) VALUES ($1) ON CONFLICT DO NOTHING", e.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		applied = true

		if _, err := tx.Exec(ctx, `
			INSERT INTO order_view (order_id, customer_id, total_cents, status, version, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (order_id) DO UPDATE SET
				customer_id = excluded.customer_id,
				total_cents = excluded.total_cents,
				status      = excluded.status,
				version     = excluded.version,
				updated_at  = excluded.updated_at
			WHERE order_view.version < excluded.version`,
			e.OrderID, e.CustomerID, e.TotalCents, e.Status, e.Version, e.OccurredAt); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO order_stats (event_type, events) VALUES ($1, 1)
			ON CONFLICT (event_type) DO UPDATE SET events = order_stats.events + 1`, e.Type)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("apply %s: %w", e.Type, err)
	}
	return applied, nil
}
