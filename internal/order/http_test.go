package order_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/daddyrusher/transactional-outbox-example/internal/order"
	"github.com/daddyrusher/transactional-outbox-example/internal/orderevent"
	"github.com/daddyrusher/transactional-outbox-example/internal/testkit"
	"github.com/daddyrusher/transactional-outbox-example/migrations"
)

type orderResponse struct {
	ID         string `json:"id"`
	CustomerID string `json:"customer_id"`
	TotalCents int64  `json:"total_cents"`
	Status     string `json:"status"`
}

func newAPI(t *testing.T) (http.Handler, *pgxpool.Pool) {
	t.Helper()
	pool := testkit.Postgres(t, migrations.Orders())
	mux := http.NewServeMux()
	order.NewService(pool).RegisterRoutes(mux)
	return mux, pool
}

func post(t *testing.T, api http.Handler, path, body string) (int, orderResponse) {
	t.Helper()
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body)))
	var got orderResponse
	if rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode response %q: %v", rec.Body, err)
		}
	}
	return rec.Code, got
}

// recordedEvents returns what the outbox holds, in publication order.
func recordedEvents(t *testing.T, pool *pgxpool.Pool) []orderevent.Event {
	t.Helper()
	rows, err := pool.Query(context.Background(), "SELECT payload::text FROM outbox ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events []orderevent.Event
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		e, err := orderevent.Decode([]byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

func countOrders(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM orders").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCreatingOrderRecordsItsEvent(t *testing.T) {
	t.Parallel()
	api, pool := newAPI(t)

	code, created := post(t, api, "/orders", `{"customer_id":"alice","total_cents":1500}`)

	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if created.ID == "" || created.CustomerID != "alice" || created.TotalCents != 1500 || created.Status != "created" {
		t.Errorf("unexpected order: %+v", created)
	}
	events := recordedEvents(t, pool)
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	e := events[0]
	if e.OrderID.String() != created.ID {
		t.Errorf("event order_id = %s, want %s", e.OrderID, created.ID)
	}
	if e.Type != "OrderCreated" || e.Status != "created" || e.Version != 1 || e.CustomerID != "alice" || e.TotalCents != 1500 {
		t.Errorf("unexpected event: %+v", e)
	}
}

func TestOrderIsNotCreatedWhenItsEventCannotBeRecorded(t *testing.T) {
	t.Parallel()
	api, pool := newAPI(t)
	if _, err := pool.Exec(context.Background(), "ALTER TABLE outbox ADD CHECK (false)"); err != nil {
		t.Fatal(err)
	}

	code, _ := post(t, api, "/orders", `{"customer_id":"alice","total_cents":1500}`)

	if code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", code)
	}
	if n := countOrders(t, pool); n != 0 {
		t.Errorf("%d orders persisted without an event, want 0", n)
	}
}

func TestInvalidOrderIsRejected(t *testing.T) {
	t.Parallel()
	api, pool := newAPI(t)

	for name, body := range map[string]string{
		"malformed json":      `{`,
		"trailing data":       `{"customer_id":"alice","total_cents":1} {}`,
		"unknown field":       `{"customer_id":"alice","total_cents":1,"status":"paid"}`,
		"missing customer":    `{"total_cents":1500}`,
		"customer too long":   `{"customer_id":"` + strings.Repeat("a", 101) + `","total_cents":1500}`,
		"zero total":          `{"customer_id":"alice","total_cents":0}`,
		"null byte in string": `{"customer_id":"a\u0000b","total_cents":1500}`,
	} {
		if code, _ := post(t, api, "/orders", body); code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, code)
		}
	}
	if n := countOrders(t, pool) + len(recordedEvents(t, pool)); n != 0 {
		t.Errorf("rejected requests left %d rows", n)
	}
}

func TestCancellingOrderRecordsNextVersion(t *testing.T) {
	t.Parallel()
	api, pool := newAPI(t)
	_, created := post(t, api, "/orders", `{"customer_id":"alice","total_cents":1500}`)

	code, cancelled := post(t, api, "/orders/"+created.ID+"/cancel", "")

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if want := (orderResponse{created.ID, "alice", 1500, "cancelled"}); cancelled != want {
		t.Errorf("order = %+v, want %+v", cancelled, want)
	}
	events := recordedEvents(t, pool)
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	e := events[1]
	if e.Type != "OrderCancelled" || e.Status != "cancelled" || e.Version != 2 || e.OrderID.String() != created.ID {
		t.Errorf("unexpected event: %+v", e)
	}
}

func TestOnlyOneOfConcurrentCancellationsSucceeds(t *testing.T) {
	t.Parallel()
	api, pool := newAPI(t)
	_, created := post(t, api, "/orders", `{"customer_id":"alice","total_cents":1500}`)

	codes := make(chan int, 8)
	for range cap(codes) {
		go func() {
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/orders/"+created.ID+"/cancel", nil))
			codes <- rec.Code
		}()
	}

	got := map[int]int{}
	for range cap(codes) {
		got[<-codes]++
	}
	if got[http.StatusOK] != 1 || got[http.StatusConflict] != 7 {
		t.Errorf("responses by status = %v, want one 200 and seven 409", got)
	}
	if n := len(recordedEvents(t, pool)); n != 2 {
		t.Errorf("got %d events, want 2", n)
	}
}

func TestCancellingUnknownOrder(t *testing.T) {
	t.Parallel()
	api, _ := newAPI(t)
	if code, _ := post(t, api, "/orders/0193e6f0-0000-7000-8000-000000000000/cancel", ""); code != http.StatusNotFound {
		t.Errorf("unknown order: status = %d, want 404", code)
	}
	if code, _ := post(t, api, "/orders/42/cancel", ""); code != http.StatusNotFound {
		t.Errorf("malformed id: status = %d, want 404", code)
	}
}
