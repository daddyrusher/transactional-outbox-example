package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
	"github.com/daddyrusher/transactional-outbox-example/internal/testkit"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

func TestKafkaOverTLSWithPassword(t *testing.T) {
	broker := testkit.Kafka(t)
	topic := broker.CreateTopic(t)
	valid := broker.Secure(t)
	produce := func(cfg platform.KafkaConfig) error {
		client, err := platform.NewKafka(cfg)
		if err != nil {
			return err
		}
		defer client.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		return client.ProduceSync(ctx, &kgo.Record{Topic: topic, Value: []byte("x")}).FirstErr()
	}

	testkit.Eventually(t, "the new user is accepted", func() bool { return produce(valid) == nil })

	wrongPassword := valid
	wrongPassword.Password = "wrong"
	if produce(wrongPassword) == nil {
		t.Error("a wrong password was accepted")
	}
	untrusted := valid
	untrusted.CAFile = ""
	if produce(untrusted) == nil {
		t.Error("a certificate from an unknown CA was accepted")
	}
}

func TestProgramRefusesOutdatedSchema(t *testing.T) {
	pool := testkit.Postgres(t, migrations.Orders())
	if err := platform.CheckSchema(t.Context(), pool, migrations.Orders()); err != nil {
		t.Errorf("current schema: %v", err)
	}
	if _, err := pool.Exec(t.Context(), "DELETE FROM goose_db_version WHERE version_id = (SELECT max(version_id) FROM goose_db_version)"); err != nil {
		t.Fatal(err)
	}
	if platform.CheckSchema(t.Context(), pool, migrations.Orders()) == nil {
		t.Error("an outdated schema was accepted")
	}
}
