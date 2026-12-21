// Command order-service accepts orders over HTTP and publishes their events.
package main

import (
	"context"
	"errors"
	"net/http"
	"os"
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
	cfg := auth.Config{
		Issuer:   os.Getenv("OIDC_ISSUER"),
		Audience: os.Getenv("OIDC_AUDIENCE"),
		JWKSURL:  os.Getenv("OIDC_JWKS_URL"),
	}
	if cfg.Issuer == "" || cfg.Audience == "" || cfg.JWKSURL == "" {
		return auth.Config{}, errors.New("OIDC_ISSUER, OIDC_AUDIENCE and OIDC_JWKS_URL must be set")
	}
	return cfg, nil
}

func run(ctx context.Context, env platform.Env) error {
	oidc, err := oidcConfig()
	if err != nil {
		return err
	}
	kafka, err := platform.NewKafka(env.KafkaBrokers)
	if err != nil {
		return err
	}
	defer kafka.Close()
	relay := outbox.NewRelay(env.Pool, outbox.NewKafkaPublisher(kafka.Client, orderevent.Topic), outbox.DefaultConfig(), env.Metrics)

	api := http.NewServeMux()
	order.NewService(env.Pool).RegisterRoutes(api)
	mux := http.NewServeMux()
	// Unauthenticated requests are limited too: they cost a signature check.
	mux.Handle("/", otelhttp.NewHandler(platform.Limit(maxInFlight, requestTimeout, auth.Require(ctx, oidc, api)), "http"))
	// Kafka is left out of readiness on purpose: orders are accepted without it.
	platform.HandleOps(mux, env.Metrics, env.Pool.Ping)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return platform.ServeHTTP(ctx, env.HTTPAddr, mux) })
	g.Go(func() error { relay.Run(ctx); return nil })
	return g.Wait()
}
