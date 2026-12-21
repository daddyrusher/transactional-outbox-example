// Package outbox delivers events at least once, in order per aggregate, without
// a distributed transaction: [Append] records an event in the transaction that
// changes the aggregate, and [Relay] publishes recorded events afterwards.
package outbox

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// Event is an event to be published.
type Event struct {
	ID          uuid.UUID
	AggregateID uuid.UUID
	Type        string
	Payload     []byte // JSON
	// TraceContext links publication to the request that caused the event.
	// Append fills it in from its context.
	TraceContext propagation.MapCarrier
}

// Append records an event as part of tx.
//
// Events of one aggregate are published in the order they were appended only if
// tx already holds a lock on the aggregate's row (or is creating that row).
func Append(ctx context.Context, tx pgx.Tx, e Event) error {
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)

	_, err := tx.Exec(ctx, `
		INSERT INTO outbox (event_id, aggregate_id, event_type, payload, trace_context)
		VALUES ($1, $2, $3, $4, $5)`,
		e.ID, e.AggregateID, e.Type, e.Payload, carrier)
	if err != nil {
		return fmt.Errorf("append %s to outbox: %w", e.Type, err)
	}
	return nil
}
