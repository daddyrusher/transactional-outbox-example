// Package platform holds the process plumbing both programs share:
// startup and shutdown, configuration, telemetry, Postgres and Kafka clients,
// deletion of expired rows and the operational HTTP endpoints.
package platform

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Config is everything a program needs from its environment. Tracing is
// configured by the standard OTEL_* variables, see [SetupTracing].
type Config struct {
	HTTPAddr     string
	DatabaseURL  string
	KafkaBrokers []string
}

// LoadConfig reads the environment and reports every missing variable at once.
func LoadConfig(defaultHTTPAddr string) (Config, error) {
	var errs []error
	required := func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is not set", name))
		}
		return value
	}

	cfg := Config{
		HTTPAddr:     defaultHTTPAddr,
		DatabaseURL:  required("DATABASE_URL"),
		KafkaBrokers: strings.Split(required("KAFKA_BROKERS"), ","),
	}
	if addr := os.Getenv("HTTP_ADDR"); addr != "" {
		cfg.HTTPAddr = addr
	}
	return cfg, errors.Join(errs...)
}
