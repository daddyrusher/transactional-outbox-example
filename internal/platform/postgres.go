package platform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// Postgres cannot tell a frozen process or a vanished host from a slow one and
// would keep the locks of its open transaction for hours. Transactions that wait
// for something other than Postgres must raise this limit for themselves.
const idleInTransactionTimeout = "5s"

// OpenPostgres returns a pool of connections to the database. A positive
// maxConns overrides the size given in the URL.
func OpenPostgres(ctx context.Context, url string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("configure postgres pool: %w", err)
	}
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = idleInTransactionTimeout
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("configure postgres pool: %w", err)
	}
	return pool, nil
}

// Migrate brings the schema up to date. Concurrent runs wait for one another.
func Migrate(ctx context.Context, pool *pgxpool.Pool, migrations fs.FS) error {
	return withMigrations(pool, migrations, func(p *goose.Provider) error {
		_, err := p.Up(ctx)
		return err
	})
}

// CheckSchema fails if the schema is older than the program needs. A newer one
// is fine: during a rollout old replicas run against the new schema.
func CheckSchema(ctx context.Context, pool *pgxpool.Pool, migrations fs.FS) error {
	return withMigrations(pool, migrations, func(p *goose.Provider) error {
		pending, err := p.HasPending(ctx)
		if err == nil && pending {
			err = errors.New("schema is out of date, run the migrate command first")
		}
		return err
	})
}

func withMigrations(pool *pgxpool.Pool, migrations fs.FS, use func(*goose.Provider) error) (err error) {
	db := stdlib.OpenDBFromPool(pool)
	defer func() { err = errors.Join(err, db.Close()) }()
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations, goose.WithSessionLocker(locker))
	if err != nil {
		return err
	}
	return use(provider)
}
