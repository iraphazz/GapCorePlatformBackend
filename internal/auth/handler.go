package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

type HandlerConfig struct {
	CookieSecure   bool
	TrustProxy     bool
	GoogleClientID string // exposed to the frontend via /api/auth/config
}

type Handler struct {
	svc        *Service
	log        *slog.Logger
	cfg        HandlerConfig
	cookieName string
	perIP      *httpx.Limiter
	perEmail   *httpx.Limiter
}

func NewHandler(svc *Service, log *slog.Logger, cfg HandlerConfig) *Handler {
	name := "gc_session"
	if cfg.CookieSecure {
		// __Host- prefix: browser enforces Secure, Path=/ and no Domain.
		name = "__Host-gc_session"
	}
	return &Handler{
		svc:        svc,
		log:        log,
		cfg:        cfg,
		cookieName: name,
		perIP:      httpx.NewLimiter(6*time.Second, 20), // ~10/min sustained per IP
		perEmail:   httpx.NewLimiter(30*time.Second, 5), // 2/min sustained per account
	}
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/config", httpx.Handle(h.log, h.config))
	mux.HandleFunc("POST /api/auth/login", httpx.Handle(h.log, h.login))
	mux.HandleFunc("POST /api/auth/google", httpx.Handle(h.log, h.loginGoogle))
	mux.HandleFunc("POST /api/auth/logout", httpx.Handle(h.log, h.logout))
	mux.HandleFunc("GET /api/auth/me", httpx.Handle(h.log, h.me))
	mux.HandleFunc("GET /api/invites/{token}", httpx.Handle(h.log, h.previewInvite))
	mux.HandleFunc("POST /api/invites/{token}/accept", httpx.Handle(h.log, h.acceptInvite))
	h.resetRoutes(mux)
}

/* ── DTOs ─────────────────────────────────────────────────────────────── */

type userDTO struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	Name     string `json:"name"`
	Picture  string `json:"picture,omitempty"`
	Provider Method `json:"provider"`
	Role     Role   `json:"role"`
}

func toDTO(u User, m Method) userDTO {
	return userDTO{ID: u.ID, Email: u.Email, Name: u.Name, Picture: u.PictureURL, Provider: m, Role: u.Role}
}

type companyDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// writeSession answers login, Google, invite acceptance and /me alike:
// who is signed in, their company and the modules their role may open.
func (h *Handler) writeSession(w http.ResponseWriter, r *http.Request, u User, m Method) error {
	c, mods, err := h.svc.Access(r.Context(), u)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"user":    toDTO(u, m),
		"company": companyDTO{ID: c.ID, Name: c.Name},
		"modules": mods,
	})
	return nil
}

var (
	errInvalidCredentials = httpx.NewError(http.StatusUnauthorized, "invalid_credentials", "E-mail ou senha incorretos.").WithField("password")
	errInvalidEmail       = httpx.NewError(http.StatusBadRequest, "invalid_email", "Digite um e-mail válido.").WithField("email")
	errMissingPassword    = httpx.NewError(http.StatusBadRequest, "missing_password", "Digite sua senha.").WithField("password")
	errDisabled           = httpx.NewError(http.StatusForbidden, "account_disabled", "Sua conta está desativada. Fale com o administrador.")
	errGoogleUnavailable  = httpx.NewError(http.StatusServiceUnavailable, "google_unavailable", "Login com Google não está configurado no servidor.")
	errGoogleRejected     = httpx.NewError(http.StatusUnauthorized, "google_rejected", "O Google não confirmou sua conta. Tente novamente.")
	errGoogleNotAllowed   = httpx.NewError(http.StatusForbidden, "google_not_allowed", "Esta conta Google não tem acesso. Peça um convite ao administrador.")
	errInviteInvalid      = httpx.NewError(http.StatusNotFound, "invite_invalid", "Este convite não é mais válido. Peça um novo ao administrador.")
	errEmailTaken         = httpx.NewError(http.StatusConflict, "email_taken", "Este e-mail já tem uma conta. Entre com ele na tela de login.")
	errWeakPassword       = httpx.NewError(http.StatusBadRequest, "weak_password", "A senha precisa ter pelo menos 8 caracteres.").WithField("password")
	errModuleUnavailable  = httpx.NewError(http.StatusForbidden, "module_unavailable", "Sua empresa ou seu papel não tem acesso a este módulo.")
)

/* ── Handlers ─────────────────────────────────────────────────────────── */

func (h *Handler) config(w http.ResponseWriter, _ *http.Request) error {
	type google struct {
		Enabled  bool   `json:"enabled"`
		ClientID string `json:"clientId,omitempty"`
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"google": google{Enabled: h.svc.google != nil, ClientID: h.cfg.GoogleClientID},
	})
	return nil
}

func (h *Handler) client(r *http.Request) Client {
	return Client{IP: httpx.ClientIP(r, h.cfg.TrustProxy), UserAgent: r.UserAgent()}
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	email := normaliseEmail(in.Email)
	if !strings.Contains(email, "@") || len(email) > 254 {
		return errInvalidEmail
	}
	if in.Password == "" {
		return errMissingPassword
	}
	if len(in.Password) > 1024 {
		return errInvalidCredentials
	}
	c := h.client(r)
	if !h.perIP.Allow(c.IP) || !h.perEmail.Allow(email) {
		return httpx.ErrTooMany
	}

	iss, err := h.svc.Login(r.Context(), email, in.Password, in.Remember, c)
	switch {
	case errors.Is(err, ErrInvalidCredentials):
		return errInvalidCredentials
	case errors.Is(err, ErrAccountDisabled):
		return errDisabled
	case err != nil:
		return err
	}
	h.setCookie(w, iss.Token, iss.Session)
	return h.writeSession(w, r, iss.User, MethodPassword)
}

func (h *Handler) loginGoogle(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Code     string `json:"code"`
		Remember bool   `json:"remember"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	if in.Code == "" || len(in.Code) > 2048 {
		return httpx.ErrBadRequest
	}
	c := h.client(r)
	if !h.perIP.Allow(c.IP) {
		return httpx.ErrTooMany
	}

	iss, err := h.svc.LoginGoogle(r.Context(), in.Code, in.Remember, c)
	switch {
	case errors.Is(err, ErrGoogleUnavailable):
		return errGoogleUnavailable
	case errors.Is(err, ErrGoogleRejected):
		return errGoogleRejected
	case errors.Is(err, ErrGoogleNotAllowed):
		return errGoogleNotAllowed
	case errors.Is(err, ErrAccountDisabled):
		return errDisabled
	case err != nil:
		return err
	}
	h.setCookie(w, iss.Token, iss.Session)
	return h.writeSession(w, r, iss.User, MethodGoogle)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(h.cookieName); err == nil {
		if err := h.svc.Logout(r.Context(), c.Value); err != nil {
			return err
		}
	}
	h.clearCookie(w)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) error {
	u, sess, err := h.current(w, r)
	if err != nil {
		return err
	}
	return h.writeSession(w, r, u, sess.Method)
}

func (h *Handler) previewInvite(w http.ResponseWriter, r *http.Request) error {
	inv, err := h.svc.PreviewInvite(r.Context(), r.PathValue("token"))
	if errors.Is(err, ErrInviteInvalid) {
		return errInviteInvalid
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invite": map[string]any{
		"email":     inv.Email,
		"role":      inv.Role,
		"company":   inv.CompanyName,
		"expiresAt": inv.ExpiresAt,
	}})
	return nil
}

func (h *Handler) acceptInvite(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	if len(in.Name) > 120 || len(in.Password) > 1024 {
		return httpx.ErrBadRequest
	}
	c := h.client(r)
	if !h.perIP.Allow(c.IP) {
		return httpx.ErrTooMany
	}
	iss, err := h.svc.AcceptInvite(r.Context(), r.PathValue("token"), in.Name, in.Password, in.Remember, c)
	switch {
	case errors.Is(err, ErrInviteInvalid):
		return errInviteInvalid
	case errors.Is(err, ErrEmailTaken):
		return errEmailTaken
	case errors.Is(err, ErrWeakPassword):
		return errWeakPassword
	case err != nil:
		return err
	}
	h.setCookie(w, iss.Token, iss.Session)
	return h.writeSession(w, r, iss.User, MethodPassword)
}

/* ── Session plumbing ─────────────────────────────────────────────────── */

func (h *Handler) current(w http.ResponseWriter, r *http.Request) (User, Session, error) {
	c, err := r.Cookie(h.cookieName)
	if err != nil {
		return User{}, Session{}, httpx.ErrUnauthorized
	}
	u, sess, extended, err := h.svc.Authenticate(r.Context(), c.Value)
	if errors.Is(err, ErrSessionInvalid) {
		h.clearCookie(w)
		return User{}, Session{}, httpx.ErrUnauthorized
	}
	if err != nil {
		return User{}, Session{}, err
	}
	if extended {
		h.setCookie(w, c.Value, sess)
	}
	return u, sess, nil
}

// Peek tells who is signed in, if anyone, without failing the request:
// for public pages that behave a little differently for the team.
func (h *Handler) Peek(w http.ResponseWriter, r *http.Request) (User, bool) {
	u, _, err := h.current(w, r)
	return u, err == nil
}

// TrustProxy says whether X-Forwarded-For is honoured (for client IPs).
func (h *Handler) TrustProxy() bool { return h.cfg.TrustProxy }

func (h *Handler) setCookie(w http.ResponseWriter, token string, s Session) {
	c := &http.Cookie{
		Name:     h.cookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   h.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	}
	if s.Persistent {
		c.Expires = s.ExpiresAt
		c.MaxAge = int(time.Until(s.ExpiresAt).Seconds())
	}
	http.SetCookie(w, c)
}

func (h *Handler) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     h.cookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   h.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

/* ── For other modules ────────────────────────────────────────────────── */

type userCtxKey struct{}

// RequireUser protects a route: 401 without a valid session, otherwise the
// user is available through UserFrom(ctx).
func (h *Handler) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _, err := h.current(w, r)
		if err != nil {
			var apiErr *httpx.Error
			if !errors.As(err, &apiErr) {
				h.log.ErrorContext(r.Context(), "auth check failed", "err", err)
				apiErr = httpx.ErrInternal
			}
			writeErr(w, apiErr)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userCtxKey{}, u)))
	})
}

func writeErr(w http.ResponseWriter, e *httpx.Error) {
	httpx.WriteJSON(w, e.Status, map[string]*httpx.Error{"error": e})
}

// RequireRole is RequireUser plus a role check (403 for the other roles).
func (h *Handler) RequireRole(roles ...Role) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return h.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, _ := UserFrom(r.Context())
			if !slices.Contains(roles, u.Role) {
				writeErr(w, httpx.ErrForbidden)
				return
			}
			next.ServeHTTP(w, r)
		}))
	}
}

// RequireModule is RequireUser plus "this company has the module and the
// user's role may use it". Every CRM/Prospecção/Social route goes behind it,
// and its queries filter by UserFrom(ctx).CompanyID.
func (h *Handler) RequireModule(module string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return h.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, _ := UserFrom(r.Context())
			ok, err := h.svc.CanUse(r.Context(), u, module)
			if err != nil {
				h.log.ErrorContext(r.Context(), "module check failed", "err", err)
				writeErr(w, httpx.ErrInternal)
				return
			}
			if !ok {
				writeErr(w, errModuleUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		}))
	}
}

func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userCtxKey{}).(User)
	return u, ok
}
