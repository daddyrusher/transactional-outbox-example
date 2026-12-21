// Package orderevent is the contract between order-service and its consumers.
package orderevent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Topic carries order events, keyed by order ID.
const Topic = "orders"

// DeadLetterTopic receives messages from topic that cannot be read as events.
func DeadLetterTopic(topic string) string { return topic + ".dlq" }

// Type says what happened to the order.
type Type string

const (
	Created   Type = "OrderCreated"
	Cancelled Type = "OrderCancelled"
)

// Event is a fact about an order. It carries the full order state as of Version,
// so a consumer that sees version N may ignore every version below N.
type Event struct {
	ID         uuid.UUID `json:"event_id"`
	Type       Type      `json:"event_type"`
	OccurredAt time.Time `json:"occurred_at"`

	OrderID    uuid.UUID `json:"order_id"`
	CustomerID string    `json:"customer_id"`
	TotalCents int64     `json:"total_cents"`
	Status     string    `json:"status"`
	Version    int32     `json:"version"`
}

// Decode parses an event and rejects one without the full order state. Unknown
// fields, types and statuses are accepted, so the producer can evolve first.
func Decode(data []byte) (Event, error) {
	var e Event
	if err := json.Unmarshal(data, &e); err != nil {
		return Event{}, fmt.Errorf("decode order event: %w", err)
	}
	if e.ID == uuid.Nil || e.OrderID == uuid.Nil || e.Type == "" ||
		e.CustomerID == "" || e.TotalCents <= 0 || e.Status == "" || e.Version < 1 {
		return Event{}, errors.New("decode order event: required field is missing or invalid")
	}
	// Postgres text cannot hold null characters, so such an event would fail forever.
	if strings.ContainsRune(string(e.Type)+e.Status+e.CustomerID, 0) {
		return Event{}, errors.New("decode order event: null character in a string")
	}
	return e, nil
}
