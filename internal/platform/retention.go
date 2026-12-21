package platform

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	expiredBatch        = 1000
	expiredBatchTimeout = 10 * time.Second
)

// DeleteExpired deletes rows older than retention every interval until ctx is
// cancelled. Failures are logged and retried. Replicas may run it concurrently.
//
// query deletes one batch, given the retention in seconds as $1 and the batch
// size as $2: small batches keep locks and WAL bursts short.
func DeleteExpired(ctx context.Context, pool *pgxpool.Pool, query string, retention, interval time.Duration) {
	for ctx.Err() == nil {
		deleted, err := deleteExpiredBatch(ctx, pool, query, retention)
		switch {
		case err != nil && ctx.Err() == nil:
			slog.ErrorContext(ctx, "deletion of expired rows failed, will retry", "error", err)
		case err == nil && deleted == expiredBatch:
			continue // there are probably more
		}
		select {
		case <-ctx.Done():
		case <-time.After(interval):
		}
	}
}

func deleteExpiredBatch(ctx context.Context, pool *pgxpool.Pool, query string, retention time.Duration) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, expiredBatchTimeout)
	defer cancel()
	tag, err := pool.Exec(ctx, query, retention.Seconds(), expiredBatch)
	return tag.RowsAffected(), err
}
