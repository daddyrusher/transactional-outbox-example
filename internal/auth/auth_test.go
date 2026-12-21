package auth_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/daddyrusher/transactional-outbox-example/internal/auth"
)

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func sign(t *testing.T, key any, alg jose.SignatureAlgorithm, claims jwt.Claims) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestOnlyValidTokensAreAccepted(t *testing.T) {
	key := newKey(t)
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: key.Public(), KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	}))
	defer jwks.Close()
	api := auth.Require(t.Context(), auth.Config{Issuer: "https://issuer", Audience: "orders", JWKSURL: jwks.URL},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, auth.CustomerID(r.Context())) }))

	valid := jwt.Claims{Issuer: "https://issuer", Audience: jwt.Audience{"orders"}, Subject: "alice", Expiry: jwt.NewNumericDate(time.Now().Add(time.Hour))}
	with := func(change func(*jwt.Claims)) jwt.Claims { c := valid; change(&c); return c }
	for name, test := range map[string]struct {
		header string
		want   int
	}{
		"valid":          {"Bearer " + sign(t, key, jose.RS256, valid), http.StatusOK},
		"missing":        {"", http.StatusUnauthorized},
		"other scheme":   {"Basic YTpi", http.StatusUnauthorized},
		"garbage":        {"Bearer garbage", http.StatusUnauthorized},
		"foreign key":    {"Bearer " + sign(t, newKey(t), jose.RS256, valid), http.StatusUnauthorized},
		"symmetric key":  {"Bearer " + sign(t, []byte("0123456789abcdef0123456789abcdef"), jose.HS256, valid), http.StatusUnauthorized},
		"other issuer":   {"Bearer " + sign(t, key, jose.RS256, with(func(c *jwt.Claims) { c.Issuer = "https://evil" })), http.StatusUnauthorized},
		"other audience": {"Bearer " + sign(t, key, jose.RS256, with(func(c *jwt.Claims) { c.Audience = jwt.Audience{"billing"} })), http.StatusUnauthorized},
		"expired":        {"Bearer " + sign(t, key, jose.RS256, with(func(c *jwt.Claims) { c.Expiry = jwt.NewNumericDate(time.Now().Add(-time.Hour)) })), http.StatusUnauthorized},
		"no subject":     {"Bearer " + sign(t, key, jose.RS256, with(func(c *jwt.Claims) { c.Subject = "" })), http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			req.Header.Set("Authorization", test.header)
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, req)
			if rec.Code != test.want {
				t.Fatalf("status = %d, want %d", rec.Code, test.want)
			}
			if test.want == http.StatusOK && rec.Body.String() != "alice" {
				t.Errorf("customer = %q, want alice", rec.Body)
			}
			if test.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Error("no challenge in the response")
			}
		})
	}
}
