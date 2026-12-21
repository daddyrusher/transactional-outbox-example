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
// committed together or not at all. Customers reach only their own orders: to
// anyone else an order does not exist.
type Service struct {
	pool *pgxpool.Pool
}

// NewService returns a Service storing orders in pool.
func NewService(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// Create accepts an order. Repeating a call with the same customer and
// idempotency key creates nothing and returns the order as it was created.
//
// The error matches ErrInvalid if the input is unacceptable and ErrKeyReused if
// the key belongs to a different request.
func (s *Service) Create(ctx context.Context, customerID, idempotencyKey string, totalCents int64) (Order, error) {
	o, err := newOrder(customerID, idempotencyKey, totalCents, now())
	if err != nil {
		return Order{}, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// A concurrent request with the same key waits here for the first one.
		tag, err := tx.Exec(ctx, `
			INSERT INTO orders (id, customer_id, total_cents, status, version, created_at, updated_at, idempotency_key)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (customer_id, idempotency_key) DO NOTHING`,
			o.ID, o.CustomerID, o.TotalCents, o.Status, o.version, o.CreatedAt, o.UpdatedAt, idempotencyKey)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.recall(ctx, tx, idempotencyKey, &o)
		}
		return record(ctx, tx, orderevent.Created, o)
	})
	if err != nil {
		return Order{}, fmt.Errorf("create order: %w", err)
	}
	return o, nil
}

// recall turns o, a repeated request, into the order the first request created.
// Everything but the ID and time of creation is determined by the request.
func (s *Service) recall(ctx context.Context, tx pgx.Tx, idempotencyKey string, o *Order) error {
	var totalCents int64
	err := tx.QueryRow(ctx, "SELECT id, total_cents, created_at FROM orders WHERE customer_id = $1 AND idempotency_key = $2",
		o.CustomerID, idempotencyKey).Scan(&o.ID, &totalCents, &o.CreatedAt)
	if err != nil {
		return err
	}
	if totalCents != o.TotalCents {
		return ErrKeyReused
	}
	o.CreatedAt = o.CreatedAt.UTC()
	o.UpdatedAt = o.CreatedAt
	return nil
}

// Get returns the customer's order or ErrNotFound.
func (s *Service) Get(ctx context.Context, customerID string, id uuid.UUID) (Order, error) {
	o, err := load(ctx, s.pool, customerID, id, "")
	if err != nil {
		return Order{}, fmt.Errorf("get order: %w", err)
	}
	return o, nil
}

// Cancel cancels the customer's order. It returns ErrNotFound or
// ErrAlreadyCancelled if there is nothing to cancel.
func (s *Service) Cancel(ctx context.Context, customerID string, id uuid.UUID) (Order, error) {
	var o Order
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) (err error) {
		// The row lock serialises changes of one order, and with them the
		// positions of its events in the outbox.
		if o, err = load(ctx, tx, customerID, id, "FOR UPDATE"); err != nil {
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
	return o, nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func load(ctx context.Context, db querier, customerID string, id uuid.UUID, lock string) (Order, error) {
	var o Order
	err := db.QueryRow(ctx, `
		SELECT id, customer_id, total_cents, status, version, created_at, updated_at
		FROM orders WHERE id = $1 AND customer_id = $2 `+lock, id, customerID).
		Scan(&o.ID, &o.CustomerID, &o.TotalCents, &o.Status, &o.version, &o.CreatedAt, &o.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, ErrNotFound
	}
	o.CreatedAt, o.UpdatedAt = o.CreatedAt.UTC(), o.UpdatedAt.UTC()
	return o, err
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
