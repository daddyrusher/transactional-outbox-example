package platform

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"
	"github.com/twmb/franz-go/plugin/kotel"
)

// KafkaConfig says how to reach a cluster.
type KafkaConfig struct {
	Brokers []string
	TLS     bool
	CAFile  string // trusts only this CA; empty means the system's
	// Username and Password, if set, authenticate with SCRAM-SHA-512.
	Username, Password string
}

// Kafka is a client that carries trace context in record headers.
type Kafka struct {
	*kgo.Client
	Tracer *kotel.Tracer
}

// NewKafka does not wait for the brokers: programs must start without them.
// Call it after [SetupTracing].
func NewKafka(cfg KafkaConfig, opts ...kgo.Opt) (*Kafka, error) {
	tracer := kotel.NewTracer()
	all := []kgo.Opt{
		kgo.SeedBrokers(cfg.Brokers...),
		// Otherwise a request already sent to a broker that stopped answering
		// ignores its deadline. A request given up on may still take effect
		// later; consumers already tolerate such duplicates.
		kgo.AllowIdempotentProduceCancellation(),
		kgo.WithHooks(kotel.NewKotel(kotel.WithTracer(tracer)).Hooks()...),
	}
	if cfg.TLS {
		tlsConfig, err := clientTLS(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("configure kafka TLS: %w", err)
		}
		all = append(all, kgo.DialTLSConfig(tlsConfig))
	}
	if cfg.Username != "" {
		all = append(all, kgo.SASL(scram.Auth{User: cfg.Username, Pass: cfg.Password}.AsSha512Mechanism()))
	}
	client, err := kgo.NewClient(append(all, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("create kafka client: %w", err)
	}
	return &Kafka{Client: client, Tracer: tracer}, nil
}

func clientTLS(caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile) //nolint:gosec // the path comes from the operator
	if err != nil {
		return nil, err
	}
	cfg.RootCAs = x509.NewCertPool()
	if !cfg.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificates in %s", caFile)
	}
	return cfg, nil
}
