package processor

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
)

// InboxRetention must exceed the longest time a message can stay in the topic:
// an event that outlives its inbox entry is applied twice when redelivered. The
// topic keeps messages for up to 8 days, see kafka-topics in docker-compose.yml.
const InboxRetention = 14 * 24 * time.Hour

// CleanInbox forgets events processed longer than retention ago, checking every
// interval until ctx is cancelled.
func CleanInbox(ctx context.Context, pool *pgxpool.Pool, retention, interval time.Duration) {
	platform.DeleteExpired(ctx, pool, `
		DELETE FROM inbox WHERE event_id IN (
			SELECT event_id FROM inbox
			WHERE processed_at < now() - make_interval(secs => $1)
			LIMIT $2
			FOR UPDATE SKIP LOCKED)`, retention, interval)
}
