// Package order accepts and cancels orders, recording an event for each change.
package order

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Limits on client input also bound the event size: an event Kafka refuses as too
// large would block everything behind it in the outbox.
const (
	maxCustomerIDLength     = 255 // the longest subject OpenID Connect allows
	maxIdempotencyKeyLength = 255
)

var (
	ErrInvalid          = errors.New("invalid order")
	ErrNotFound         = errors.New("order not found")
	ErrAlreadyCancelled = errors.New("order is already cancelled")
	ErrKeyReused        = errors.New("idempotency key was already used for a different order")
)

type Status string

const (
	StatusCreated   Status = "created"
	StatusCancelled Status = "cancelled"
)

type Order struct {
	ID         uuid.UUID `json:"id"`
	CustomerID string    `json:"customer_id"`
	TotalCents int64     `json:"total_cents"`
	Status     Status    `json:"status"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`

	// version grows by one with every change and orders the order's events.
	version int32
}

func newOrder(customerID, idempotencyKey string, totalCents int64, now time.Time) (Order, error) {
	switch {
	case customerID == "" || utf8.RuneCountInString(customerID) > maxCustomerIDLength:
		return Order{}, invalid(fmt.Sprintf("customer ID must be 1 to %d characters long", maxCustomerIDLength))
	case strings.ContainsRune(customerID, 0):
		return Order{}, invalid("customer ID must not contain null characters")
	case idempotencyKey == "" || len(idempotencyKey) > maxIdempotencyKeyLength || !utf8.ValidString(idempotencyKey):
		return Order{}, invalid(fmt.Sprintf("Idempotency-Key header must be 1 to %d characters long", maxIdempotencyKeyLength))
	case totalCents <= 0:
		return Order{}, invalid("total_cents must be positive")
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Order{}, err
	}
	return Order{
		ID:         id,
		CustomerID: customerID,
		TotalCents: totalCents,
		Status:     StatusCreated,
		CreatedAt:  now,
		UpdatedAt:  now,
		version:    1,
	}, nil
}

func (o *Order) cancel(now time.Time) error {
	if o.Status == StatusCancelled {
		return ErrAlreadyCancelled
	}
	o.Status = StatusCancelled
	o.UpdatedAt = now
	o.version++
	return nil
}

type invalidError string

func invalid(reason string) error         { return invalidError(reason) }
func (e invalidError) Error() string      { return string(e) }
func (invalidError) Is(target error) bool { return target == ErrInvalid }
