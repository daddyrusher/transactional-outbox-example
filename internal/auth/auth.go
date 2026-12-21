// Package auth establishes which customer a request comes from.
package auth

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Config names the OpenID Connect provider whose access tokens are accepted.
type Config struct {
	Issuer   string
	Audience string
	// JWKSURL is where the provider publishes its keys. Keys are fetched on
	// first use, so the program starts even while the provider is down.
	JWKSURL string
}

// Require lets through only requests with a valid bearer token. Handlers behind
// it learn the customer from [CustomerID].
func Require(ctx context.Context, cfg Config, next http.Handler) http.Handler {
	// Keys are still refreshed while the last requests are drained on shutdown.
	keys := oidc.NewRemoteKeySet(context.WithoutCancel(ctx), cfg.JWKSURL)
	verifier := oidc.NewVerifier(cfg.Issuer, keys, &oidc.Config{
		ClientID:             cfg.Audience,
		SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256},
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || raw == "" {
			unauthorized(w, `Bearer`)
			return
		}
		token, err := verifier.Verify(r.Context(), raw)
		if err != nil || token.Subject == "" {
			slog.WarnContext(r.Context(), "token rejected", "error", err)
			unauthorized(w, `Bearer error="invalid_token"`)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithCustomerID(r.Context(), token.Subject)))
	})
}

func unauthorized(w http.ResponseWriter, challenge string) {
	w.Header().Set("WWW-Authenticate", challenge)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"a valid bearer token is required"}` + "\n"))
}

type customerKey struct{}

// WithCustomerID returns a context of a request made by the customer.
func WithCustomerID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, customerKey{}, id)
}

// CustomerID returns the authenticated customer. It panics when there is none:
// the handler was mounted without [Require], and serving it would be a hole.
func CustomerID(ctx context.Context) string {
	return ctx.Value(customerKey{}).(string)
}
