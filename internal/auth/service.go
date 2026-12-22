package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
)

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrAccountDisabled    = errors.New("account disabled")
	ErrGoogleNotAllowed   = errors.New("google account not allowed")
	ErrGoogleUnavailable  = errors.New("google sign-in not configured")
	ErrSessionInvalid     = errors.New("session invalid")
	ErrInviteInvalid      = errors.New("invitation invalid or expired")
	ErrEmailTaken         = errors.New("e-mail already has an account")
	ErrWeakPassword       = errors.New("password too short")
)

// MinPasswordLen is enforced on every password the API accepts.
const MinPasswordLen = 8

type ServiceConfig struct {
	SessionTTL      time.Duration
	SessionTTLShort time.Duration
}

type Service struct {
	store  Store
	google GoogleVerifier // nil when Google sign-in is not configured
	cfg    ServiceConfig
	now    func() time.Time

	// Password reset links (WithMail). Without a sender, no link is sent.
	mail   mail.Sender
	appURL string
	log    *slog.Logger
}

func NewService(store Store, google GoogleVerifier, cfg ServiceConfig) *Service {
	return &Service{store: store, google: google, cfg: cfg, now: time.Now}
}

// Client describes who is asking, recorded on the session for auditing.
type Client struct {
	IP        string
	UserAgent string
}

// Issued is a fresh session plus the raw token for the cookie.
type Issued struct {
	Token   string
	Session Session
	User    User
}

func normaliseEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

func (s *Service) Login(ctx context.Context, email, password string, remember bool, c Client) (Issued, error) {
	u, err := s.store.UserByEmail(ctx, normaliseEmail(email))
	switch {
	case errors.Is(err, ErrNotFound):
		_, _ = VerifyPassword(password, dummyHash) // same cost as a real check
		return Issued{}, ErrInvalidCredentials
	case err != nil:
		return Issued{}, err
	}
	if u.PasswordHash == "" {
		_, _ = VerifyPassword(password, dummyHash)
		return Issued{}, ErrInvalidCredentials
	}
	ok, err := VerifyPassword(password, u.PasswordHash)
	if err != nil {
		return Issued{}, err
	}
	if !ok {
		return Issued{}, ErrInvalidCredentials
	}
	if u.Status != "active" {
		return Issued{}, ErrAccountDisabled
	}
	return s.issue(ctx, u, MethodPassword, remember, c)
}

func (s *Service) LoginGoogle(ctx context.Context, code string, remember bool, c Client) (Issued, error) {
	if s.google == nil {
		return Issued{}, ErrGoogleUnavailable
	}
	p, err := s.google.Verify(ctx, code)
	if err != nil {
		return Issued{}, err
	}

	u, err := s.store.UserByGoogleSub(ctx, p.Sub)
	if errors.Is(err, ErrNotFound) {
		u, err = s.store.UserByEmail(ctx, p.Email)
		switch {
		case err == nil:
			// Existing account with the same (Google-verified) e-mail: link it.
			u, err = s.store.LinkGoogle(ctx, u.ID, p)
		case errors.Is(err, ErrNotFound):
			// New people only join through an invitation sent to this e-mail,
			// which Google has just verified they own.
			inv, ierr := s.store.InviteByEmail(ctx, p.Email)
			if errors.Is(ierr, ErrNotFound) {
				return Issued{}, ErrGoogleNotAllowed
			}
			if ierr != nil {
				return Issued{}, ierr
			}
			name := p.Name
			if name == "" {
				name = nameFromEmail(p.Email)
			}
			u, err = s.store.AcceptInvite(ctx, inv.ID, User{
				CompanyID: inv.CompanyID, Role: inv.Role, Email: p.Email, Name: name, GoogleSub: p.Sub, PictureURL: p.Picture,
			})
		}
	}
	if err != nil {
		return Issued{}, err
	}
	if u.Status != "active" {
		return Issued{}, ErrAccountDisabled
	}
	return s.issue(ctx, u, MethodGoogle, remember, c)
}

func (s *Service) issue(ctx context.Context, u User, m Method, remember bool, c Client) (Issued, error) {
	token, hash, err := NewToken()
	if err != nil {
		return Issued{}, err
	}
	ttl := s.cfg.SessionTTLShort
	if remember {
		ttl = s.cfg.SessionTTL
	}
	sess, err := s.store.CreateSession(ctx, NewSession{
		TokenHash:  hash,
		UserID:     u.ID,
		Method:     m,
		Persistent: remember,
		ExpiresAt:  s.now().Add(ttl),
		IP:         c.IP,
		UserAgent:  c.UserAgent,
	})
	if err != nil {
		return Issued{}, err
	}
	_ = s.store.TouchLogin(ctx, u.ID)
	return Issued{Token: token, Session: sess, User: u}, nil
}

// Authenticate resolves a cookie token. Sessions slide: once a quarter of the
// lifetime has passed, expiry is pushed forward (`extended` tells the caller to
// refresh the cookie).
func (s *Service) Authenticate(ctx context.Context, token string) (u User, sess Session, extended bool, err error) {
	if token == "" {
		return User{}, Session{}, false, ErrSessionInvalid
	}
	sess, err = s.store.SessionByTokenHash(ctx, HashToken(token))
	if errors.Is(err, ErrNotFound) {
		return User{}, Session{}, false, ErrSessionInvalid
	}
	if err != nil {
		return User{}, Session{}, false, err
	}
	u, err = s.store.UserByID(ctx, sess.UserID)
	if errors.Is(err, ErrNotFound) || (err == nil && u.Status != "active") {
		_ = s.store.DeleteSessionByTokenHash(ctx, HashToken(token))
		return User{}, Session{}, false, ErrSessionInvalid
	}
	if err != nil {
		return User{}, Session{}, false, err
	}

	ttl := s.cfg.SessionTTLShort
	if sess.Persistent {
		ttl = s.cfg.SessionTTL
	}
	if remaining := sess.ExpiresAt.Sub(s.now()); remaining < ttl*3/4 {
		sess.ExpiresAt = s.now().Add(ttl)
		if err := s.store.ExtendSession(ctx, sess.ID, sess.ExpiresAt); err != nil {
			return User{}, Session{}, false, err
		}
		extended = true
	}
	return u, sess, extended, nil
}

func (s *Service) Logout(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	return s.store.DeleteSessionByTokenHash(ctx, HashToken(token))
}

// CreatePasswordUser is used by the admin CLI (`api create-user`).
func (s *Service) CreatePasswordUser(ctx context.Context, companyID string, role Role, email, name, password string) (User, error) {
	email = normaliseEmail(email)
	if !strings.Contains(email, "@") {
		return User{}, fmt.Errorf("invalid e-mail %q", email)
	}
	if !role.Valid() {
		return User{}, fmt.Errorf("invalid role %q (admin, manager or seller)", role)
	}
	if len(password) < MinPasswordLen {
		return User{}, fmt.Errorf("password must have at least %d characters", MinPasswordLen)
	}
	if name == "" {
		name = nameFromEmail(email)
	}
	hash, err := HashPassword(password)
	if err != nil {
		return User{}, err
	}
	return s.store.CreateUser(ctx, User{CompanyID: companyID, Role: role, Email: email, Name: name, PasswordHash: hash})
}

// Access is what the signed-in user's company gives them: the company itself
// and the modules their role may open.
func (s *Service) Access(ctx context.Context, u User) (Company, []string, error) {
	c, err := s.store.CompanyByID(ctx, u.CompanyID)
	if err != nil {
		return Company{}, nil, err
	}
	mods, err := s.store.ModulesFor(ctx, u.CompanyID, u.Role)
	return c, mods, err
}

// CanUse reports whether the user's role may open the module in their company.
func (s *Service) CanUse(ctx context.Context, u User, module string) (bool, error) {
	mods, err := s.store.ModulesFor(ctx, u.CompanyID, u.Role)
	return slices.Contains(mods, module), err
}

// PreviewInvite resolves an invitation link for the accept screen.
func (s *Service) PreviewInvite(ctx context.Context, token string) (Invite, error) {
	if token == "" {
		return Invite{}, ErrInviteInvalid
	}
	inv, err := s.store.InviteByTokenHash(ctx, HashToken(token))
	if errors.Is(err, ErrNotFound) {
		return Invite{}, ErrInviteInvalid
	}
	return inv, err
}

// AcceptInvite creates the invited account with a password and signs it in.
func (s *Service) AcceptInvite(ctx context.Context, token, name, password string, remember bool, c Client) (Issued, error) {
	inv, err := s.PreviewInvite(ctx, token)
	if err != nil {
		return Issued{}, err
	}
	if len(password) < MinPasswordLen {
		return Issued{}, ErrWeakPassword
	}
	if _, err := s.store.UserByEmail(ctx, inv.Email); err == nil {
		return Issued{}, ErrEmailTaken
	} else if !errors.Is(err, ErrNotFound) {
		return Issued{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = nameFromEmail(inv.Email)
	}
	hash, err := HashPassword(password)
	if err != nil {
		return Issued{}, err
	}
	u, err := s.store.AcceptInvite(ctx, inv.ID, User{
		CompanyID: inv.CompanyID, Role: inv.Role, Email: inv.Email, Name: name, PasswordHash: hash,
	})
	if err != nil {
		return Issued{}, err
	}
	return s.issue(ctx, u, MethodPassword, remember, c)
}

// "davi.teixeira@gapcore.com" → "Davi Teixeira"
func nameFromEmail(email string) string {
	local, _, _ := strings.Cut(email, "@")
	var parts []string
	for _, p := range strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' }) {
		parts = append(parts, strings.ToUpper(p[:1])+strings.ToLower(p[1:]))
	}
	return strings.Join(parts, " ")
}

// DeleteExpiredSessions is run periodically by the server.
func (s *Service) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	return s.store.DeleteExpiredSessions(ctx)
}
