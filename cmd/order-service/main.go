// Command order-service accepts orders over HTTP and publishes their events.
package main

import (
	"context"
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/errgroup"

	"github.com/daddyrusher/transactional-outbox-example/internal/order"
	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/outbox"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

func main() {
	platform.Main(platform.Program{
		Name:       "order-service",
		HTTPAddr:   ":8080",
		Migrations: migrations.Orders(),
		Run:        run,
	})
}

func run(ctx context.Context, env platform.Env) error {
	kafka, err := platform.NewKafka(env.KafkaBrokers)
	if err != nil {
		return err
	}
	defer kafka.Close()
	relay := outbox.NewRelay(env.Pool, outbox.NewKafkaPublisher(kafka.Client, orderevent.Topic), outbox.DefaultConfig(), env.Metrics)

	api := http.NewServeMux()
	order.NewService(env.Pool).RegisterRoutes(api)
	mux := http.NewServeMux()
	mux.Handle("/", otelhttp.NewHandler(api, "http"))
	// Kafka is left out of readiness on purpose: orders are accepted without it.
	platform.HandleOps(mux, env.Metrics, env.Pool.Ping)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return platform.ServeHTTP(ctx, env.HTTPAddr, mux) })
	g.Go(func() error { relay.Run(ctx); return nil })
	return g.Wait()
}
