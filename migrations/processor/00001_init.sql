-- +goose Up

-- One row per event whose effects have been applied.
CREATE TABLE inbox (
    event_id     uuid        PRIMARY KEY,
    processed_at timestamptz NOT NULL DEFAULT now()
);

-- Latest known state of every order.
CREATE TABLE order_view (
    order_id    uuid        PRIMARY KEY,
    customer_id text        NOT NULL,
    total_cents bigint      NOT NULL,
    status      text        NOT NULL,
    version     integer     NOT NULL,
    updated_at  timestamptz NOT NULL
);

-- A counter is not idempotent: without the inbox every redelivery would skew it.
CREATE TABLE order_stats (
    event_type text   PRIMARY KEY,
    events     bigint NOT NULL
);

-- +goose Down
DROP TABLE order_stats;
DROP TABLE order_view;
DROP TABLE inbox;
