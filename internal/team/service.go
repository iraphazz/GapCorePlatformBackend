package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
)

var (
	ErrInvalidEmail    = errors.New("invalid e-mail")
	ErrInvalidRole     = errors.New("invalid role")
	ErrInvalidStatus   = errors.New("invalid status")
	ErrInvalidModule   = errors.New("module not enabled for the company")
	ErrEmailHasAccount = errors.New("e-mail already has an account")
	ErrSelfChange      = errors.New("cannot change your own role or status")
)

const InviteTTL = 7 * 24 * time.Hour

type Service struct {
	store  Store
	mail   mail.Sender
	appURL string // where invitation links point, e.g. http://localhost:5173
	now    func() time.Time
}

func NewService(store Store, sender mail.Sender, appURL string) *Service {
	return &Service{store: store, mail: sender, appURL: strings.TrimRight(appURL, "/"), now: time.Now}
}

// Sent is the outcome of creating or re-sending an invitation. The link is
// returned once (only its hash is stored) so the admin can share it by hand
// when e-mail is not configured or failed.
type Sent struct {
	Invitation Invitation
	Link       string
	EmailSent  bool
}

func (s *Service) List(ctx context.Context, actor auth.User) ([]Member, []Invitation, error) {
	members, err := s.store.Members(ctx, actor.CompanyID)
	if err != nil {
		return nil, nil, err
	}
	invites, err := s.store.Invitations(ctx, actor.CompanyID)
	return members, invites, err
}

func (s *Service) Invite(ctx context.Context, actor auth.User, email string, role auth.Role) (Sent, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if at := strings.IndexByte(email, '@'); at < 1 || at == len(email)-1 || len(email) > 254 || strings.ContainsAny(email, " \r\n") {
		return Sent{}, ErrInvalidEmail
	}
	if !role.Valid() {
		return Sent{}, ErrInvalidRole
	}
	taken, err := s.store.EmailHasAccount(ctx, email)
	if err != nil {
		return Sent{}, err
	}
	if taken {
		return Sent{}, ErrEmailHasAccount
	}
	token, hash, err := auth.NewToken()
	if err != nil {
		return Sent{}, err
	}
	inv, err := s.store.UpsertInvitation(ctx, NewInvitation{
		CompanyID: actor.CompanyID,
		Email:     email,
		Role:      role,
		TokenHash: hash,
		InvitedBy: actor.ID,
		ExpiresAt: s.now().Add(InviteTTL),
	})
	if err != nil {
		return Sent{}, err
	}
	return s.deliver(ctx, actor, inv, token), nil
}

// Resend issues a fresh link (the old one stops working) and a new expiry.
func (s *Service) Resend(ctx context.Context, actor auth.User, id string) (Sent, error) {
	token, hash, err := auth.NewToken()
	if err != nil {
		return Sent{}, err
	}
	inv, err := s.store.RotateInvitation(ctx, actor.CompanyID, id, hash, s.now().Add(InviteTTL))
	if err != nil {
		return Sent{}, err
	}
	return s.deliver(ctx, actor, inv, token), nil
}

func (s *Service) Revoke(ctx context.Context, actor auth.User, id string) error {
	return s.store.DeleteInvitation(ctx, actor.CompanyID, id)
}

var roleLabel = map[auth.Role]string{
	auth.RoleAdmin:   "administrador(a)",
	auth.RoleManager: "gestor(a)",
	auth.RoleSeller:  "vendedor(a)",
}

func (s *Service) deliver(ctx context.Context, actor auth.User, inv Invitation, token string) Sent {
	link := s.appURL + "/#/convite/" + token
	out := Sent{Invitation: inv, Link: link}
	if !s.mail.Enabled() {
		return out
	}
	company, err := s.store.CompanyName(ctx, actor.CompanyID)
	if err != nil {
		return out
	}
	err = s.mail.Send(ctx, mail.Message{
		To:      inv.Email,
		Subject: fmt.Sprintf("%s convidou você para o GapCore", actor.Name),
		Text: fmt.Sprintf(`Olá!

%s convidou você para entrar na equipe %s no GapCore como %s.

Para criar seu acesso, abra o link abaixo (válido até %s):

%s

Se você não esperava este convite, pode ignorar este e-mail.
`, actor.Name, company, roleLabel[inv.Role], inv.ExpiresAt.Format("02/01/2006"), link),
	})
	out.EmailSent = err == nil
	return out
}

func (s *Service) UpdateMember(ctx context.Context, actor auth.User, id string, c MemberChange) (Member, error) {
	if id == actor.ID {
		// Also guarantees the company always keeps at least one active admin.
		return Member{}, ErrSelfChange
	}
	if c.Role != nil && !c.Role.Valid() {
		return Member{}, ErrInvalidRole
	}
	if c.Status != nil && *c.Status != "active" && *c.Status != "disabled" {
		return Member{}, ErrInvalidStatus
	}
	return s.store.UpdateMember(ctx, actor.CompanyID, id, c)
}

func (s *Service) Modules(ctx context.Context, actor auth.User) ([]ModuleAccess, error) {
	return s.store.Modules(ctx, actor.CompanyID)
}

// SetModuleRoles chooses which roles see a module. Admins always do.
func (s *Service) SetModuleRoles(ctx context.Context, actor auth.User, module string, roles []auth.Role) (ModuleAccess, error) {
	clean := []auth.Role{auth.RoleAdmin}
	for _, r := range roles {
		if !r.Valid() {
			return ModuleAccess{}, ErrInvalidRole
		}
		if !slices.Contains(clean, r) {
			clean = append(clean, r)
		}
	}
	slices.SortFunc(clean, func(a, b auth.Role) int { return slices.Index(auth.Roles, a) - slices.Index(auth.Roles, b) })
	return s.store.SetModuleRoles(ctx, actor.CompanyID, module, clean)
}
