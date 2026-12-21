// Command order-service accepts orders over HTTP and publishes their events.
package main

import (
	"context"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"golang.org/x/sync/errgroup"

	"github.com/daddyrusher/transactional-outbox-example/internal/auth"
	"github.com/daddyrusher/transactional-outbox-example/internal/order"
	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/outbox"
	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

const (
	maxInFlight    = 200
	relayConns     = 3 // publication, cleanup and metrics
	requestTimeout = 10 * time.Second
)

func main() {
	platform.Main(platform.Program{
		Name:       "order-service",
		HTTPAddr:   ":8080",
		Migrations: migrations.Orders(),
		Run:        run,
	})
}

func oidcConfig() (auth.Config, error) {
	var env platform.Env
	cfg := auth.Config{
		Issuer:   env.Require("OIDC_ISSUER"),
		Audience: env.Require("OIDC_AUDIENCE"),
		JWKSURL:  env.Require("OIDC_JWKS_URL"),
	}
	return cfg, env.Err()
}

func run(ctx context.Context, rt platform.Runtime) error {
	oidc, err := oidcConfig()
	if err != nil {
		return err
	}
	kafka, err := platform.NewKafka(rt.Kafka)
	if err != nil {
		return err
	}
	defer kafka.Close()
	// Requests must not be able to starve the relay of connections.
	relayPool, err := platform.OpenPostgres(ctx, rt.DatabaseURL, relayConns)
	if err != nil {
		return err
	}
	defer relayPool.Close()
	relay := outbox.NewRelay(relayPool, outbox.NewKafkaPublisher(kafka.Client, orderevent.Topic), outbox.DefaultConfig(), rt.Metrics)

	api := http.NewServeMux()
	order.NewService(rt.Pool).RegisterRoutes(api)
	mux := http.NewServeMux()
	// Unauthenticated requests are limited too: they cost a signature check.
	mux.Handle("/", otelhttp.NewHandler(platform.Limit(maxInFlight, requestTimeout, auth.Require(ctx, oidc, api)), "http"))
	// Kafka is left out of readiness on purpose: orders are accepted without it.
	platform.HandleOps(mux, rt.Metrics, rt.Pool.Ping)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return platform.ServeHTTP(ctx, rt.HTTPAddr, mux) })
	g.Go(func() error { relay.Run(ctx); return nil })
	return g.Wait()
}
