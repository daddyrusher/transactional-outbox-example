package testkit

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
)

// Secure returns how to reach the broker over TLS as a newly created user.
func (b *Broker) Secure(t testing.TB) platform.KafkaConfig {
	t.Helper()
	cfg := platform.KafkaConfig{Brokers: []string{b.secure}, TLS: true, CAFile: b.caFile, Username: "app", Password: rand.Text()}
	client, err := kgo.NewClient(kgo.SeedBrokers(b.Addr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	resp, err := kadm.NewClient(client).AlterUserSCRAMs(context.Background(), nil,
		[]kadm.UpsertSCRAM{{User: cfg.Username, Password: cfg.Password, Mechanism: kadm.ScramSha512, Iterations: 4096}})
	if err == nil {
		err = resp.Error()
	}
	if err != nil {
		t.Fatalf("create kafka user: %v", err)
	}
	return cfg
}

// selfSigned returns a server key with its certificate, and a file with the
// certificate for clients to trust.
func selfSigned() (keystore []byte, caFile string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"}, // Java refuses an empty issuer
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, "", err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, "", err
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	file, err := os.CreateTemp("", "kafka-ca-*.pem")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(cert); err != nil {
		return nil, "", err
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), cert...), file.Name(), nil
}
