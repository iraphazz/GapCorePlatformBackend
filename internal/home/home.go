// Package home serves the home screen's numbers. Each business module
// registers a Provider when it is built; a module without one (or without data
// yet) answers null, and the frontend shows "sem dados ainda" instead of
// inventing numbers.
package home

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

// Range is the period picked on the home screen.
type Range string

const (
	Day   Range = "day"
	Week  Range = "week"
	Month Range = "month"
)

// Provider returns a module's home data for the user's company, or nil when
// there is nothing to show yet. Queries must filter by u.CompanyID.
type Provider func(ctx context.Context, u auth.User, r Range) (any, error)

type Handler struct {
	auth      *auth.Service
	guard     *auth.Handler
	log       *slog.Logger
	providers map[string]Provider
}

func NewHandler(authSvc *auth.Service, guard *auth.Handler, log *slog.Logger) *Handler {
	return &Handler{auth: authSvc, guard: guard, log: log, providers: map[string]Provider{}}
}

// Register is called by a module (e.g. crm) when it is wired in server.New.
func (h *Handler) Register(module string, p Provider) { h.providers[module] = p }

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("GET /api/home", h.guard.RequireUser(httpx.Handle(h.log, h.get)))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) error {
	u, _ := auth.UserFrom(r.Context())
	rng := Range(r.URL.Query().Get("range"))
	if rng != Day && rng != Month {
		rng = Week
	}
	_, mods, err := h.auth.Access(r.Context(), u)
	if err != nil {
		return err
	}
	data := make(map[string]any, len(mods))
	for _, m := range mods {
		data[m] = nil
		if p := h.providers[m]; p != nil {
			v, err := p(r.Context(), u, rng)
			if err != nil {
				return err
			}
			data[m] = v
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"range": rng, "modules": data})
	return nil
}
