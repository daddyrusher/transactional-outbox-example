-- +goose Up
-- Null only for orders created before the key was required.
ALTER TABLE orders ADD COLUMN idempotency_key text;
ALTER TABLE orders ADD CONSTRAINT orders_idempotency_key UNIQUE (customer_id, idempotency_key);

-- +goose Down
ALTER TABLE orders DROP COLUMN idempotency_key;
