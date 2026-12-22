package notify

import (
	"log/slog"
	"net/http"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

type Handler struct {
	svc  *Service
	auth *auth.Handler
	log  *slog.Logger
}

func NewHandler(svc *Service, authHTTP *auth.Handler, log *slog.Logger) *Handler {
	return &Handler{svc: svc, auth: authHTTP, log: log}
}

// Routes: everyone signed in has a bell; each person only sees their own.
func (h *Handler) Routes(mux *http.ServeMux) {
	handle := func(pattern string, fn httpx.HandlerFunc) {
		mux.Handle(pattern, h.auth.RequireUser(httpx.Handle(h.log, fn)))
	}
	handle("GET /api/notifications", h.list)
	handle("POST /api/notifications/read", h.read)
	handle("PUT /api/notifications/prefs", h.prefs)
}

func user(r *http.Request) auth.User {
	u, _ := auth.UserFrom(r.Context())
	return u
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	items, unread, email, err := h.svc.List(r.Context(), user(r).ID, 30)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "unread": unread, "email": email})
	return nil
}

func (h *Handler) read(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		IDs []string `json:"ids"`
		All bool     `json:"all"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	if len(in.IDs) > 100 {
		return httpx.ErrBadRequest
	}
	if err := h.svc.MarkRead(r.Context(), user(r).ID, in.IDs, in.All); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) prefs(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email bool `json:"email"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	if err := h.svc.SetEmail(r.Context(), user(r).ID, in.Email); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
