// Package team lets a company's admins manage their people: invite by e-mail,
// change roles, deactivate, and choose which roles see each module.
// Accepting an invitation (creating the account) lives in auth.
package team

import (
	"context"
	"errors"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

type Member struct {
	ID          string
	Email       string
	Name        string
	PictureURL  string
	Role        auth.Role
	Status      string // active | disabled
	CreatedAt   time.Time
	LastLoginAt *time.Time
}

type Invitation struct {
	ID            string
	Email         string
	Role          auth.Role
	InvitedByName string
	CreatedAt     time.Time
	ExpiresAt     time.Time
}

type NewInvitation struct {
	CompanyID string
	Email     string
	Role      auth.Role
	TokenHash []byte
	InvitedBy string
	ExpiresAt time.Time
}

// ModuleAccess is one module the company has and the roles that see it.
type ModuleAccess struct {
	Module string
	Roles  []auth.Role
}

// MemberChange is a partial update; nil fields stay as they are.
type MemberChange struct {
	Role   *auth.Role
	Status *string
}

var ErrNotFound = errors.New("not found")

// Store is scoped by company on every call: one company never reads or
// changes another's rows.
type Store interface {
	CompanyName(ctx context.Context, companyID string) (string, error)
	Members(ctx context.Context, companyID string) ([]Member, error)
	// UpdateMember applies the change; disabling also ends the member's sessions.
	UpdateMember(ctx context.Context, companyID, id string, c MemberChange) (Member, error)

	// Invitations lists the open (not accepted) ones, expired included.
	Invitations(ctx context.Context, companyID string) ([]Invitation, error)
	// UpsertInvitation replaces any open invitation for the same e-mail.
	UpsertInvitation(ctx context.Context, n NewInvitation) (Invitation, error)
	RotateInvitation(ctx context.Context, companyID, id string, hash []byte, expiresAt time.Time) (Invitation, error)
	DeleteInvitation(ctx context.Context, companyID, id string) error
	EmailHasAccount(ctx context.Context, email string) (bool, error)

	Modules(ctx context.Context, companyID string) ([]ModuleAccess, error)
	SetModuleRoles(ctx context.Context, companyID, module string, roles []auth.Role) (ModuleAccess, error)
}
