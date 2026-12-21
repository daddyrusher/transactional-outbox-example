// Command order-processor builds a view of orders from their events.
package main

import (
	"context"
	"net/http"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/internal/processor"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

const (
	consumerGroup        = "order-processor"
	inboxCleanupInterval = time.Hour
)

func main() {
	platform.Main(platform.Program{
		Name:       "order-processor",
		HTTPAddr:   ":8081",
		Migrations: migrations.Processor(),
		Run:        run,
	})
}

func run(ctx context.Context, rt platform.Runtime) error {
	consumer, err := processor.NewConsumer(rt.Kafka, consumerGroup, orderevent.Topic, processor.NewProjection(rt.Pool), rt.Metrics)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	platform.HandleOps(mux, rt.Metrics, rt.Pool.Ping)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return platform.ServeHTTP(ctx, rt.HTTPAddr, mux) })
	g.Go(func() error { consumer.Run(ctx); return nil })
	g.Go(func() error {
		processor.CleanInbox(ctx, rt.Pool, processor.InboxRetention, inboxCleanupInterval)
		return nil
	})
	return g.Wait()
}
