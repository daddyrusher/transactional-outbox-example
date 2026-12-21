-- +goose Up
-- Every event is inserted, updated and deleted, so the table collects dead rows
-- fast. By default vacuum waits for a fifth of the table to be dead; wait for a
-- fixed number of rows instead, however large the table is.
ALTER TABLE outbox SET (autovacuum_vacuum_scale_factor = 0, autovacuum_vacuum_threshold = 10000);

-- +goose Down
ALTER TABLE outbox RESET (autovacuum_vacuum_scale_factor, autovacuum_vacuum_threshold);
