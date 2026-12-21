package orderevent_test

import (
	"strings"
	"testing"

	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
)

func TestDecodeAcceptsAdditionsFromNewerProducers(t *testing.T) {
	e, err := orderevent.Decode([]byte(`{
		"event_id":"0193e6f0-0000-7000-8000-000000000001","event_type":"OrderShipped","occurred_at":"2026-01-02T03:04:05Z",
		"order_id":"0193e6f0-0000-7000-8000-000000000002","customer_id":"alice","total_cents":1500,
		"status":"shipped","version":3,"carrier":"new field"}`))
	if err != nil {
		t.Fatal(err)
	}
	if e.Type != "OrderShipped" || e.Status != "shipped" || e.Version != 3 || e.CustomerID != "alice" || e.TotalCents != 1500 {
		t.Errorf("unexpected event: %+v", e)
	}
}

func TestDecodeRejectsUnusableEvents(t *testing.T) {
	const valid = `{"event_id":"0193e6f0-0000-7000-8000-000000000001","event_type":"OrderCreated",` +
		`"order_id":"0193e6f0-0000-7000-8000-000000000002","customer_id":"alice","total_cents":1500,"status":"created","version":1}`
	if _, err := orderevent.Decode([]byte(valid)); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"empty":            ``,
		"not json":         `garbage`,
		"old format":       `{"id":0,"status":"created"}`,
		"no event id":      strings.Replace(valid, `"event_id"`, `"x"`, 1),
		"no customer":      strings.Replace(valid, `"alice"`, `""`, 1),
		"no total":         strings.Replace(valid, `1500`, `0`, 1),
		"no version":       strings.Replace(valid, `"version":1`, `"version":0`, 1),
		"version overflow": strings.Replace(valid, `"version":1`, `"version":2147483648`, 1),
		"null character":   strings.Replace(valid, `alice`, `a\u0000`, 1),
	} {
		if _, err := orderevent.Decode([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
