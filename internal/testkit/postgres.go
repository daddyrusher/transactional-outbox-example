// Package testkit runs the real dependencies integration tests need. Containers
// are shared by a test binary; every test gets its own database and topic.
package testkit

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
)

const postgresImage = "postgres:18.7-alpine"

var postgresURL = sync.OnceValues(func() (string, error) {
	ctx := context.Background()
	container, err := postgres.Run(ctx, postgresImage, postgres.BasicWaitStrategies())
	if err != nil {
		return "", fmt.Errorf("start postgres: %w", err)
	}
	return container.ConnectionString(ctx, "sslmode=disable")
})

// Postgres returns a pool connected to a fresh, migrated database.
func Postgres(t testing.TB, migrations fs.FS) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()

	adminURL, err := postgresURL()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect to postgres: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()

	name := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}

	dbURL, err := url.Parse(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	dbURL.Path = "/" + name
	pool, err := platform.OpenPostgres(ctx, dbURL.String(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := platform.Migrate(ctx, pool, migrations); err != nil {
		t.Fatal(err)
	}
	return pool
}
