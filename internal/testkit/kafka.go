package testkit

import (
	"context"
	"fmt"
	"os/exec"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
)

const (
	kafkaImage = "apache/kafka:4.4.0"
	kafkaPort  = "9092/tcp"
	// The broker must advertise its mapped port, which is known only once the
	// container runs, so the container waits for this script.
	kafkaStartScript = "/tmp/start.sh"
	kafkaSecurePort  = "9094/tcp"
	kafkaKeystore    = "/tmp/server.pem"
)

// Broker is a single-node Kafka cluster.
type Broker struct {
	Addr      string // plaintext
	secure    string // TLS and SCRAM
	caFile    string
	container testcontainers.Container
}

var startBroker = sync.OnceValues(func() (*Broker, error) {
	ctx := context.Background()
	keystore, caFile, err := selfSigned()
	if err != nil {
		return nil, err
	}
	b := &Broker{caFile: caFile}
	_, err = testcontainers.Run(ctx, kafkaImage,
		testcontainers.WithExposedPorts(kafkaPort, kafkaSecurePort),
		testcontainers.WithEnv(map[string]string{
			"KAFKA_NODE_ID":                          "1",
			"KAFKA_PROCESS_ROLES":                    "broker,controller",
			"KAFKA_LISTENERS":                        "PLAINTEXT://:9092,CONTROLLER://:9093,SECURE://:9094",
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":   "PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT,SECURE:SASL_SSL",
			"KAFKA_CONTROLLER_LISTENER_NAMES":        "CONTROLLER",
			"KAFKA_CONTROLLER_QUORUM_VOTERS":         "1@localhost:9093",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR": "1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS": "0",
			"KAFKA_AUTO_CREATE_TOPICS_ENABLE":        "false",

			"KAFKA_LISTENER_NAME_SECURE_SSL_KEYSTORE_TYPE":                  "PEM",
			"KAFKA_LISTENER_NAME_SECURE_SSL_KEYSTORE_LOCATION":              kafkaKeystore,
			"KAFKA_LISTENER_NAME_SECURE_SASL_ENABLED_MECHANISMS":            "SCRAM-SHA-512",
			"KAFKA_LISTENER_NAME_SECURE_SCRAM___SHA___512_SASL_JAAS_CONFIG": "org.apache.kafka.common.security.scram.ScramLoginModule required;",
		}),
		testcontainers.WithEntrypoint("sh", "-c", "while [ ! -f "+kafkaStartScript+" ]; do sleep 0.1; done; exec sh "+kafkaStartScript),
		testcontainers.WithLifecycleHooks(testcontainers.ContainerLifecycleHooks{
			PostStarts: []testcontainers.ContainerHook{func(ctx context.Context, c testcontainers.Container) error {
				addr, err := c.PortEndpoint(ctx, kafkaPort, "")
				if err != nil {
					return err
				}
				secure, err := c.PortEndpoint(ctx, kafkaSecurePort, "")
				if err != nil {
					return err
				}
				b.Addr, b.secure, b.container = addr, secure, c
				if err := c.CopyToContainer(ctx, keystore, kafkaKeystore, 0o644); err != nil {
					return err
				}
				script := fmt.Sprintf("export KAFKA_ADVERTISED_LISTENERS=PLAINTEXT://%s,SECURE://%s\nexec /etc/kafka/docker/run\n", addr, secure)
				if err := c.CopyToContainer(ctx, []byte(script), kafkaStartScript, 0o644); err != nil {
					return err
				}
				return wait.ForLog("Kafka Server started").WaitUntilReady(ctx, c)
			}},
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("start kafka: %w", err)
	}
	return b, nil
})

// Kafka returns the broker shared by the test binary.
func Kafka(t testing.TB) *Broker {
	t.Helper()
	b, err := startBroker()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// CreateTopic creates a uniquely named topic together with its dead letter topic.
func (b *Broker) CreateTopic(t testing.TB) string {
	t.Helper()
	client, err := kgo.NewClient(kgo.SeedBrokers(b.Addr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	topic := "orders-" + uuid.NewString()
	resp, err := kadm.NewClient(client).CreateTopics(context.Background(), 3, 1, nil, topic, orderevent.DeadLetterTopic(topic))
	if err == nil {
		err = resp.Error()
	}
	if err != nil {
		t.Fatalf("create topics: %v", err)
	}
	return topic
}

// Committed returns how many messages of topic the group has committed.
func (b *Broker) Committed(t testing.TB, group, topic string) int64 {
	t.Helper()
	client, err := kgo.NewClient(kgo.SeedBrokers(b.Addr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var offsets kadm.OffsetResponses
	Eventually(t, "the group coordinator answers", func() bool { // it starts with the first group
		offsets, err = kadm.NewClient(client).FetchOffsets(context.Background(), group)
		if err != nil && !kerr.IsRetriable(err) {
			t.Fatal(err)
		}
		return err == nil
	})
	var committed int64
	offsets.Each(func(o kadm.OffsetResponse) {
		if o.Topic == topic {
			committed += max(o.At, 0)
		}
	})
	return committed
}

// Pause freezes the broker: connections stay open but nothing answers. Tests
// that pause the shared broker must not run in parallel with others.
func (b *Broker) Pause(t testing.TB)  { t.Helper(); b.docker(t, "pause") }
func (b *Broker) Resume(t testing.TB) { t.Helper(); b.docker(t, "unpause") }

func (b *Broker) docker(t testing.TB, command string) {
	t.Helper()
	if out, err := exec.CommandContext(context.Background(), "docker", command, b.container.GetContainerID()).CombinedOutput(); err != nil {
		t.Fatalf("docker %s: %v: %s", command, err, out)
	}
}
