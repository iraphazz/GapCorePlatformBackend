package team

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"time"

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

// Routes: managers see the team; only admins change it.
func (h *Handler) Routes(mux *http.ServeMux) {
	view := h.auth.RequireRole(auth.RoleAdmin, auth.RoleManager)
	admin := h.auth.RequireRole(auth.RoleAdmin)
	handle := func(pattern string, guard func(http.Handler) http.Handler, fn httpx.HandlerFunc) {
		mux.Handle(pattern, guard(httpx.Handle(h.log, fn)))
	}
	handle("GET /api/team", view, h.list)
	handle("POST /api/team/invites", admin, h.invite)
	handle("POST /api/team/invites/{id}/resend", admin, h.resend)
	handle("DELETE /api/team/invites/{id}", admin, h.revoke)
	handle("PATCH /api/team/members/{id}", admin, h.updateMember)
	handle("GET /api/team/modules", admin, h.modules)
	handle("PUT /api/team/modules/{module}", admin, h.setModuleRoles)
}

/* ── DTOs ─────────────────────────────────────────────────────────────── */

type memberDTO struct {
	ID          string     `json:"id"`
	Email       string     `json:"email"`
	Name        string     `json:"name"`
	Picture     string     `json:"picture,omitempty"`
	Role        auth.Role  `json:"role"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastLoginAt *time.Time `json:"lastLoginAt"`
}

func toMember(m Member) memberDTO {
	return memberDTO{ID: m.ID, Email: m.Email, Name: m.Name, Picture: m.PictureURL, Role: m.Role, Status: m.Status, CreatedAt: m.CreatedAt, LastLoginAt: m.LastLoginAt}
}

type inviteDTO struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Role      auth.Role `json:"role"`
	InvitedBy string    `json:"invitedBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	Expired   bool      `json:"expired"`
}

func toInvite(i Invitation, now time.Time) inviteDTO {
	return inviteDTO{ID: i.ID, Email: i.Email, Role: i.Role, InvitedBy: i.InvitedByName, CreatedAt: i.CreatedAt, ExpiresAt: i.ExpiresAt, Expired: !i.ExpiresAt.After(now)}
}

type moduleDTO struct {
	Module string      `json:"module"`
	Roles  []auth.Role `json:"roles"`
}

var (
	errInvalidEmail  = httpx.NewError(http.StatusBadRequest, "invalid_email", "Digite um e-mail válido.").WithField("email")
	errInvalidRole   = httpx.NewError(http.StatusBadRequest, "invalid_role", "Escolha um papel válido.").WithField("role")
	errHasAccount    = httpx.NewError(http.StatusConflict, "email_taken", "Este e-mail já tem uma conta no GapCore.").WithField("email")
	errSelfChange    = httpx.NewError(http.StatusForbidden, "self_change", "Você não pode mudar o seu próprio papel nem se desativar.")
	errMemberMissing = httpx.NewError(http.StatusNotFound, "not_found", "Pessoa não encontrada na sua equipe.")
	errInviteMissing = httpx.NewError(http.StatusNotFound, "not_found", "Convite não encontrado.")
	errModuleMissing = httpx.NewError(http.StatusNotFound, "not_found", "Sua empresa não tem este módulo.")
)

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func actor(r *http.Request) auth.User {
	u, _ := auth.UserFrom(r.Context())
	return u
}

func mapErr(err error, missing *httpx.Error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return missing
	case errors.Is(err, ErrInvalidEmail):
		return errInvalidEmail
	case errors.Is(err, ErrInvalidRole), errors.Is(err, ErrInvalidStatus):
		return errInvalidRole
	case errors.Is(err, ErrEmailHasAccount):
		return errHasAccount
	case errors.Is(err, ErrSelfChange):
		return errSelfChange
	case errors.Is(err, ErrInvalidModule):
		return errModuleMissing
	}
	return err
}

/* ── Handlers ─────────────────────────────────────────────────────────── */

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	members, invites, err := h.svc.List(r.Context(), actor(r))
	if err != nil {
		return err
	}
	now := time.Now()
	out := struct {
		Members []memberDTO `json:"members"`
		Invites []inviteDTO `json:"invites"`
	}{Members: []memberDTO{}, Invites: []inviteDTO{}}
	for _, m := range members {
		out.Members = append(out.Members, toMember(m))
	}
	for _, i := range invites {
		out.Invites = append(out.Invites, toInvite(i, now))
	}
	httpx.WriteJSON(w, http.StatusOK, out)
	return nil
}

func (h *Handler) writeSent(w http.ResponseWriter, status int, s Sent) {
	httpx.WriteJSON(w, status, map[string]any{
		"invite":    toInvite(s.Invitation, time.Now()),
		"link":      s.Link,
		"emailSent": s.EmailSent,
	})
}

func (h *Handler) invite(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email string    `json:"email"`
		Role  auth.Role `json:"role"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	sent, err := h.svc.Invite(r.Context(), actor(r), in.Email, in.Role)
	if err != nil {
		return mapErr(err, errInviteMissing)
	}
	h.writeSent(w, http.StatusCreated, sent)
	return nil
}

func (h *Handler) resend(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		return errInviteMissing
	}
	sent, err := h.svc.Resend(r.Context(), actor(r), id)
	if err != nil {
		return mapErr(err, errInviteMissing)
	}
	h.writeSent(w, http.StatusOK, sent)
	return nil
}

func (h *Handler) revoke(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		return errInviteMissing
	}
	if err := h.svc.Revoke(r.Context(), actor(r), id); err != nil {
		return mapErr(err, errInviteMissing)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) updateMember(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	if !uuidRe.MatchString(id) {
		return errMemberMissing
	}
	var in MemberChangeJSON
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	if in.Role == nil && in.Status == nil {
		return httpx.ErrBadRequest
	}
	m, err := h.svc.UpdateMember(r.Context(), actor(r), id, MemberChange(in))
	if err != nil {
		return mapErr(err, errMemberMissing)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"member": toMember(m)})
	return nil
}

// MemberChangeJSON is the PATCH body: {"role": "manager"} and/or {"status": "disabled"}.
type MemberChangeJSON struct {
	Role   *auth.Role `json:"role"`
	Status *string    `json:"status"`
}

func (h *Handler) modules(w http.ResponseWriter, r *http.Request) error {
	mods, err := h.svc.Modules(r.Context(), actor(r))
	if err != nil {
		return err
	}
	out := []moduleDTO{}
	for _, m := range mods {
		out = append(out, moduleDTO(m))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"modules": out})
	return nil
}

func (h *Handler) setModuleRoles(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Roles []auth.Role `json:"roles"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	m, err := h.svc.SetModuleRoles(r.Context(), actor(r), r.PathValue("module"), in.Roles)
	if err != nil {
		return mapErr(err, errModuleMissing)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"module": moduleDTO(m)})
	return nil
}
