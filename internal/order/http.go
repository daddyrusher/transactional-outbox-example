package order

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/daddyrusher/transactional-outbox-example/internal/auth"
)

const maxBodyBytes = 16 << 10

// RegisterRoutes adds the order endpoints to mux, which must be served behind
// [auth.Require].
func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /orders", s.handleCreate)
	mux.HandleFunc("GET /orders/{id}", s.handleGet)
	mux.HandleFunc("POST /orders/{id}/cancel", s.handleCancel)
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TotalCents int64 `json:"total_cents"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"malformed request: " + err.Error()})
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, errorResponse{"malformed request: unexpected data after the order"})
		return
	}

	o, err := s.Create(r.Context(), auth.CustomerID(r.Context()), r.Header.Get("Idempotency-Key"), req.TotalCents)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, o)
}

func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) {
	s.handleExisting(w, r, s.Get)
}

func (s *Service) handleCancel(w http.ResponseWriter, r *http.Request) {
	s.handleExisting(w, r, s.Cancel)
}

func (s *Service) handleExisting(w http.ResponseWriter, r *http.Request, action func(context.Context, string, uuid.UUID) (Order, error)) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, r, ErrNotFound) // no order can have such an ID
		return
	}
	o, err := action(r.Context(), auth.CustomerID(r.Context()), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

type errorResponse struct {
	Error string `json:"error"`
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrInvalid):
		writeJSON(w, http.StatusBadRequest, errorResponse{err.Error()})
	case errors.Is(err, ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorResponse{ErrNotFound.Error()})
	case errors.Is(err, ErrAlreadyCancelled):
		writeJSON(w, http.StatusConflict, errorResponse{ErrAlreadyCancelled.Error()})
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusServiceUnavailable, errorResponse{"the request took too long, repeat it with the same Idempotency-Key"})
	case errors.Is(err, ErrKeyReused):
		writeJSON(w, http.StatusUnprocessableEntity, errorResponse{ErrKeyReused.Error()})
	default:
		slog.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		writeJSON(w, http.StatusInternalServerError, errorResponse{"internal error"})
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status is already sent; a failed write means the client is gone.
	_ = json.NewEncoder(w).Encode(body)
}
