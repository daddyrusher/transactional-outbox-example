// Package platform holds the process plumbing both programs share: startup and
// shutdown, configuration, telemetry, Postgres and Kafka clients, deletion of
// expired rows and the operational HTTP endpoints.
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
	HTTPAddr string
	// DatabaseURL also carries TLS and pool settings, for example
	// sslmode=verify-full&sslrootcert=/path&pool_max_conns=10.
	DatabaseURL string
	Kafka       KafkaConfig
}

// LoadConfig reads the environment and reports every problem at once.
func LoadConfig(defaultHTTPAddr string) (Config, error) {
	var env Env
	cfg := Config{
		HTTPAddr:    httpAddr(defaultHTTPAddr),
		DatabaseURL: env.Require("DATABASE_URL"),
		Kafka: KafkaConfig{
			Brokers:  strings.Split(env.Require("KAFKA_BROKERS"), ","),
			CAFile:   os.Getenv("KAFKA_CA_FILE"),
			Username: os.Getenv("KAFKA_USERNAME"),
			Password: os.Getenv("KAFKA_PASSWORD"),
		},
	}
	switch tls := os.Getenv("KAFKA_TLS"); tls {
	case "true":
		cfg.Kafka.TLS = true
	case "", "false":
	default:
		env.Reject("KAFKA_TLS must be true or false, not %q", tls)
	}
	if !cfg.Kafka.TLS && (cfg.Kafka.CAFile != "" || cfg.Kafka.Username != "") {
		env.Reject("KAFKA_CA_FILE and KAFKA_USERNAME need KAFKA_TLS=true")
	}
	if (cfg.Kafka.Username == "") != (cfg.Kafka.Password == "") {
		env.Reject("KAFKA_USERNAME and KAFKA_PASSWORD must be set together")
	}
	return cfg, env.Err()
}

func httpAddr(fallback string) string {
	if addr := os.Getenv("HTTP_ADDR"); addr != "" {
		return addr
	}
	return fallback
}

// Env reads environment variables and collects what is wrong with them.
type Env struct{ errs []error }

// Require returns the variable, which must be set.
func (e *Env) Require(name string) string {
	value := os.Getenv(name)
	if value == "" {
		e.Reject("%s is not set", name)
	}
	return value
}

// Reject records a problem.
func (e *Env) Reject(format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf(format, args...))
}

// Err returns all recorded problems, or nil.
func (e *Env) Err() error { return errors.Join(e.errs...) }
