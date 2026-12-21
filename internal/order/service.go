package order

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/outbox"
)

// Service changes orders. An order and the event describing its change are
// committed together or not at all.
type Service struct {
	pool *pgxpool.Pool
}

func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// Create accepts an order. It returns an error matching ErrInvalid if the input
// is unacceptable.
func (s *Service) Create(ctx context.Context, customerID string, totalCents int64) (Order, error) {
	o, err := newOrder(customerID, totalCents, now())
	if err != nil {
		return Order{}, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO orders (id, customer_id, total_cents, status, version, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			o.ID, o.CustomerID, o.TotalCents, o.Status, o.version, o.CreatedAt, o.UpdatedAt)
		if err != nil {
			return err
		}
		return record(ctx, tx, orderevent.Created, o)
	})
	if err != nil {
		return Order{}, fmt.Errorf("create order: %w", err)
	}
	return o, nil
}

// Cancel cancels an order. It returns ErrNotFound or ErrAlreadyCancelled if
// there is nothing to cancel.
func (s *Service) Cancel(ctx context.Context, id uuid.UUID) (Order, error) {
	var o Order
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The row lock serialises changes of one order, and with them the
		// positions of its events in the outbox.
		err := tx.QueryRow(ctx, `
			SELECT id, customer_id, total_cents, status, version, created_at, updated_at
			FROM orders WHERE id = $1 FOR UPDATE`, id).
			Scan(&o.ID, &o.CustomerID, &o.TotalCents, &o.Status, &o.version, &o.CreatedAt, &o.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := o.cancel(now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE orders SET status = $2, version = $3, updated_at = $4 WHERE id = $1",
			o.ID, o.Status, o.version, o.UpdatedAt); err != nil {
			return err
		}
		return record(ctx, tx, orderevent.Cancelled, o)
	})
	if err != nil {
		return Order{}, fmt.Errorf("cancel order: %w", err)
	}
	o.CreatedAt = o.CreatedAt.UTC()
	return o, nil
}

func record(ctx context.Context, tx pgx.Tx, eventType orderevent.Type, o Order) error {
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(orderevent.Event{
		ID:         id,
		Type:       eventType,
		OccurredAt: o.UpdatedAt,
		OrderID:    o.ID,
		CustomerID: o.CustomerID,
		TotalCents: o.TotalCents,
		Status:     string(o.Status),
		Version:    o.version,
	})
	if err != nil {
		return err
	}
	return outbox.Append(ctx, tx, outbox.Event{
		ID:          id,
		AggregateID: o.ID,
		Type:        string(eventType),
		Payload:     payload,
	})
}

// now has the precision of a Postgres timestamp, so a returned order equals the
// stored one.
func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
