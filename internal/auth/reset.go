package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
)

// "Esqueci minha senha": a one-time link by e-mail, valid for ResetTTL. Using
// it sets the new password, closes every other session and signs the person in.

const ResetTTL = time.Hour

var ErrResetInvalid = errors.New("password reset link invalid or expired")

// WithMail lets the service send reset links. appURL is the frontend address.
func (s *Service) WithMail(sender mail.Sender, appURL string, log *slog.Logger) *Service {
	s.mail, s.appURL, s.log = sender, strings.TrimRight(appURL, "/"), log
	return s
}

// RequestPasswordReset never tells whether the e-mail has an account: the
// caller always answers the same, and the e-mail goes out in the background so
// response time does not tell either.
func (s *Service) RequestPasswordReset(ctx context.Context, email string, c Client) error {
	u, err := s.store.UserByEmail(ctx, normaliseEmail(email))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if u.Status != "active" || s.mail == nil {
		return nil
	}
	token, hash, err := NewToken()
	if err != nil {
		return err
	}
	if err := s.store.CreatePasswordReset(ctx, u.ID, hash, s.now().Add(ResetTTL), c.IP); err != nil {
		return err
	}
	link := s.appURL + "/#/redefinir-senha/" + token
	msg := mail.Message{
		To:      u.Email,
		Subject: "Redefinir sua senha do GapCore",
		Text: fmt.Sprintf(`Olá, %s!

Recebemos um pedido para redefinir a senha da sua conta no GapCore.

Para criar uma senha nova, abra o link abaixo (vale por 1 hora e só pode ser usado uma vez):

%s

Se não foi você, ignore este e-mail: sua senha continua a mesma.
`, firstName(u.Name), link),
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := s.mail.Send(ctx, msg); err != nil && s.log != nil {
			s.log.ErrorContext(ctx, "password reset e-mail failed", "err", err)
		}
	}()
	return nil
}

// CheckPasswordReset tells the reset screen whether the link still works.
func (s *Service) CheckPasswordReset(ctx context.Context, token string) (string, error) {
	if token == "" {
		return "", ErrResetInvalid
	}
	email, err := s.store.PasswordResetEmail(ctx, HashToken(token))
	if errors.Is(err, ErrNotFound) {
		return "", ErrResetInvalid
	}
	return email, err
}

func (s *Service) ResetPassword(ctx context.Context, token, password string, remember bool, c Client) (Issued, error) {
	if token == "" {
		return Issued{}, ErrResetInvalid
	}
	if len(password) < MinPasswordLen {
		return Issued{}, ErrWeakPassword
	}
	// A disabled account keeps its password and its link: nothing changes.
	email, err := s.CheckPasswordReset(ctx, token)
	if err != nil {
		return Issued{}, err
	}
	if cur, err := s.store.UserByEmail(ctx, email); err != nil {
		return Issued{}, err
	} else if cur.Status != "active" {
		return Issued{}, ErrAccountDisabled
	}
	hash, err := HashPassword(password)
	if err != nil {
		return Issued{}, err
	}
	u, err := s.store.ConsumePasswordReset(ctx, HashToken(token), hash)
	if errors.Is(err, ErrNotFound) {
		return Issued{}, ErrResetInvalid
	}
	if err != nil {
		return Issued{}, err
	}
	if u.Status != "active" {
		return Issued{}, ErrAccountDisabled
	}
	return s.issue(ctx, u, MethodPassword, remember, c)
}

func firstName(name string) string {
	if f, _, ok := strings.Cut(strings.TrimSpace(name), " "); ok {
		return f
	}
	return name
}

/* ── HTTP ─────────────────────────────────────────────────────────────── */

var errResetInvalid = httpx.NewError(http.StatusNotFound, "reset_invalid", "Este link expirou ou já foi usado. Peça um novo na tela de login.")

func (h *Handler) resetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/auth/password/forgot", httpx.Handle(h.log, h.forgotPassword))
	mux.HandleFunc("GET /api/auth/password/reset/{token}", httpx.Handle(h.log, h.checkReset))
	mux.HandleFunc("POST /api/auth/password/reset/{token}", httpx.Handle(h.log, h.resetPassword))
}

func (h *Handler) forgotPassword(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email string `json:"email"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	email := normaliseEmail(in.Email)
	if !strings.Contains(email, "@") || len(email) > 254 {
		return errInvalidEmail
	}
	c := h.client(r)
	if !h.perIP.Allow(c.IP) || !h.perEmail.Allow("reset:"+email) {
		return httpx.ErrTooMany
	}
	if err := h.svc.RequestPasswordReset(r.Context(), email, c); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) checkReset(w http.ResponseWriter, r *http.Request) error {
	email, err := h.svc.CheckPasswordReset(r.Context(), r.PathValue("token"))
	if errors.Is(err, ErrResetInvalid) {
		return errResetInvalid
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"email": email})
	return nil
}

func (h *Handler) resetPassword(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	if len(in.Password) > 1024 {
		return httpx.ErrBadRequest
	}
	c := h.client(r)
	if !h.perIP.Allow(c.IP) {
		return httpx.ErrTooMany
	}
	iss, err := h.svc.ResetPassword(r.Context(), r.PathValue("token"), in.Password, in.Remember, c)
	switch {
	case errors.Is(err, ErrResetInvalid):
		return errResetInvalid
	case errors.Is(err, ErrWeakPassword):
		return errWeakPassword
	case errors.Is(err, ErrAccountDisabled):
		return errDisabled
	case err != nil:
		return err
	}
	h.setCookie(w, iss.Token, iss.Session)
	return h.writeSession(w, r, iss.User, MethodPassword)
}

/* ── PostgreSQL ───────────────────────────────────────────────────────── */

func (s *PgStore) CreatePasswordReset(ctx context.Context, userID string, hash []byte, expiresAt time.Time, ip string) error {
	var addr *netip.Addr
	if a, err := netip.ParseAddr(ip); err == nil {
		addr = &a
	}
	_, err := s.db.Exec(ctx, `INSERT INTO password_resets (user_id, token_hash, expires_at, ip) VALUES ($1, $2, $3, $4)`,
		userID, hash, expiresAt, addr)
	return err
}

func (s *PgStore) PasswordResetEmail(ctx context.Context, hash []byte) (string, error) {
	var email string
	err := s.db.QueryRow(ctx, `SELECT u.email::text FROM password_resets r JOIN users u ON u.id = r.user_id
		WHERE r.token_hash = $1 AND r.used_at IS NULL AND r.expires_at > now()`, hash).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return email, err
}

// ConsumePasswordReset sets the password, spends every open link of the
// person and ends their sessions (whoever had the old password is out).
func (s *PgStore) ConsumePasswordReset(ctx context.Context, hash []byte, passwordHash string) (User, error) {
	var out User
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var userID string
		err := tx.QueryRow(ctx, `SELECT user_id::text FROM password_resets
			WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now() FOR UPDATE`, hash).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2, updated_at = now() WHERE id = $1`, userID, passwordHash); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE password_resets SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, userID); err != nil {
			return err
		}
		out, err = scanUser(tx.QueryRow(ctx, `SELECT `+userCols+userFrom+`WHERE u.id = $1`, userID))
		return err
	})
	return out, err
}
