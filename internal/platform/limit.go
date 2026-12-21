package platform

import (
	"context"
	"net/http"
	"time"
)

// Limit bounds how many requests next serves at once and how long each may
// take. When a dependency slows down, the excess is refused immediately with 503
// rather than piling up.
func Limit(maxInFlight int, timeout time.Duration, next http.Handler) http.Handler {
	slots := make(chan struct{}, maxInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, `{"error":"too many requests in progress"}`, http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
