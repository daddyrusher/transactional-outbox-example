// Command order-service accepts orders over HTTP and publishes their events.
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
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/errgroup"

	"github.com/daddyrusher/transactional-outbox-example/internal/order"
	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/outbox"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("order-service failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := platform.LoadConfig(":8080")
	if err != nil {
		return err
	}
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		return platform.CheckHealth(context.Background(), cfg.HTTPAddr)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	flushTraces, err := platform.SetupTracing(ctx, "order-service")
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

	pool, err := platform.OpenPostgres(ctx, cfg.DatabaseURL, migrations.Orders())
	if err != nil {
		return err
	}
	defer pool.Close()

	kafka, err := platform.NewKafka(cfg.KafkaBrokers)
	if err != nil {
		return err
	}
	defer kafka.Close()

	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	relay := outbox.NewRelay(pool, outbox.NewKafkaPublisher(kafka.Client, orderevent.Topic), outbox.DefaultConfig(), registry)

	api := http.NewServeMux()
	order.NewService(pool).RegisterRoutes(api)

	mux := http.NewServeMux()
	mux.Handle("/", otelhttp.NewHandler(api, "http"))
	// Kafka is left out of readiness on purpose: orders are accepted without it.
	platform.HandleOps(mux, registry, pool.Ping)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return platform.ServeHTTP(ctx, cfg.HTTPAddr, mux) })
	g.Go(func() error { relay.Run(ctx); return nil })
	return g.Wait()
}
