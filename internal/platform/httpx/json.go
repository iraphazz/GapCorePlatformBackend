// Package httpx holds the HTTP plumbing shared by every module: JSON in/out,
// a single error shape, middleware and rate limiting.
package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
)

// Error is the one error shape the API returns:
//
//	{"error": {"code": "invalid_credentials", "message": "…", "field": "password"}}
//
// Message is user-facing (pt-BR); Code is stable for clients to branch on.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func NewError(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func (e *Error) WithField(f string) *Error {
	c := *e
	c.Field = f
	return &c
}

var (
	ErrBadRequest   = NewError(http.StatusBadRequest, "bad_request", "Requisição inválida.")
	ErrUnauthorized = NewError(http.StatusUnauthorized, "unauthorized", "Sua sessão expirou. Entre novamente.")
	ErrForbidden    = NewError(http.StatusForbidden, "forbidden", "Acesso negado.")
	ErrNotFound     = NewError(http.StatusNotFound, "not_found", "Recurso não encontrado.")
	ErrTooMany      = NewError(http.StatusTooManyRequests, "rate_limited", "Muitas tentativas. Aguarde um instante e tente novamente.")
	ErrInternal     = NewError(http.StatusInternalServerError, "internal", "Algo deu errado do nosso lado. Tente novamente.")
)

// HandlerFunc is an http.HandlerFunc that returns an error; Handle turns it into a response.
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

// Handle adapts a HandlerFunc. Unknown errors are logged and hidden behind ErrInternal.
func Handle(log *slog.Logger, h HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := h(w, r)
		if err == nil {
			return
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) {
			log.ErrorContext(r.Context(), "request failed", "err", err, "path", r.URL.Path, "request_id", RequestID(r.Context()))
			apiErr = ErrInternal
		}
		WriteJSON(w, apiErr.Status, map[string]*Error{"error": apiErr})
	}
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// DecodeJSON reads a small JSON body strictly: size-capped, single object, no unknown fields.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return ErrBadRequest
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ErrBadRequest
	}
	return nil
}
