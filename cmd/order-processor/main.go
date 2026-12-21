// Command order-processor builds a view of orders from their events.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"golang.org/x/sync/errgroup"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/internal/processor"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

const consumerGroup = "order-processor"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("order-processor failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := platform.LoadConfig(":8081")
	if err != nil {
		return err
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		return platform.CheckHealth(context.Background(), cfg.HTTPAddr)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	flushTraces, err := platform.SetupTracing(ctx, "order-processor")
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := flushTraces(ctx); err != nil {
			slog.Error("flush traces", "error", err)
		}
	}()

	pool, err := platform.OpenPostgres(ctx, cfg.DatabaseURL, migrations.Processor())
	if err != nil {
		return err
	}
	defer pool.Close()

	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	consumer, err := processor.NewConsumer(cfg.KafkaBrokers, consumerGroup, orderevent.Topic, processor.NewProjection(pool), registry)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	platform.HandleOps(mux, registry, pool.Ping)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return platform.ServeHTTP(ctx, cfg.HTTPAddr, mux) })
	g.Go(func() error { consumer.Run(ctx); return nil })
	return g.Wait()
}
