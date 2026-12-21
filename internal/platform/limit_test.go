package platform_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/daddyrusher/transactional-outbox-example/internal/platform"
)

func TestLimitRefusesExcessAndRecovers(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	api := platform.Limit(1, time.Minute, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	serve := func() int {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		return rec.Code
	}
	first := make(chan int, 1)
	go func() { first <- serve() }()
	<-entered

	if code := serve(); code != http.StatusServiceUnavailable {
		t.Errorf("excess request: status = %d, want 503", code)
	}
	close(release)
	if code := <-first; code != http.StatusOK {
		t.Errorf("first request: status = %d, want 200", code)
	}
	if code := serve(); code != http.StatusOK {
		t.Errorf("after release: status = %d, want 200", code)
	}
}

func TestLimitCancelsSlowRequests(t *testing.T) {
	api := platform.Limit(1, 10*time.Millisecond, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("status = %d, want the handler's own answer", rec.Code)
	}
}
