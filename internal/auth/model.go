// Package auth is the identity module: users, password and Google sign-in,
// and server-side sessions carried in an HttpOnly cookie.
package auth

import (
	"context"
	"errors"
	"time"
)

type User struct {
	ID           string
	CompanyID    string
	Role         Role
	Email        string
	Name         string
	PasswordHash string // empty when the account has no password
	GoogleSub    string
	PictureURL   string
	Status       string
	CreatedAt    time.Time
	LastLoginAt  *time.Time
}

// Role is what a user may do inside their company.
type Role string

const (
	RoleAdmin   Role = "admin"   // everything, including the team and module access
	RoleManager Role = "manager" // sees the team, manages the sales work
	RoleSeller  Role = "seller"  // their own work
)

func (r Role) Valid() bool { return r == RoleAdmin || r == RoleManager || r == RoleSeller }

// Roles lists every role, from most to least privileged.
var Roles = []Role{RoleAdmin, RoleManager, RoleSeller}

// Module ids match the frontend modules (src/modules/<id>).
const (
	ModuleCRM      = "crm"
	ModuleProspect = "prospect"
	ModuleSocial   = "social"
	ModuleWorld    = "world"
)

var Modules = []string{ModuleCRM, ModuleProspect, ModuleSocial, ModuleWorld}

type Company struct {
	ID     string
	Name   string
	Slug   string
	Status string
}

// Invite is an open invitation to join a company.
type Invite struct {
	ID          string
	CompanyID   string
	CompanyName string
	Email       string
	Role        Role
	ExpiresAt   time.Time
}

type Method string

const (
	MethodPassword Method = "password"
	MethodGoogle   Method = "google"
)

type Session struct {
	ID         string
	UserID     string
	Method     Method
	Persistent bool
	ExpiresAt  time.Time
	LastSeenAt time.Time
}

// NewSession is what the service asks the store to persist.
type NewSession struct {
	TokenHash  []byte
	UserID     string
	Method     Method
	Persistent bool
	ExpiresAt  time.Time
	IP         string
	UserAgent  string
}

// GoogleProfile is the verified identity extracted from Google's ID token.
type GoogleProfile struct {
	Sub     string
	Email   string
	Name    string
	Picture string
}

var ErrNotFound = errors.New("not found")

// Store is everything auth needs from persistence. PgStore implements it;
// tests use an in-memory fake.
type Store interface {
	UserByEmail(ctx context.Context, email string) (User, error)
	UserByID(ctx context.Context, id string) (User, error)
	UserByGoogleSub(ctx context.Context, sub string) (User, error)
	CreateUser(ctx context.Context, u User) (User, error)
	LinkGoogle(ctx context.Context, userID string, p GoogleProfile) (User, error)
	TouchLogin(ctx context.Context, userID string) error

	CompanyByID(ctx context.Context, id string) (Company, error)
	// ModulesFor lists the modules of the company that the role may use.
	ModulesFor(ctx context.Context, companyID string, role Role) ([]string, error)

	// Open (not accepted, not expired) invitations.
	InviteByTokenHash(ctx context.Context, hash []byte) (Invite, error)
	InviteByEmail(ctx context.Context, email string) (Invite, error)
	// AcceptInvite creates the user and closes the invitation atomically.
	AcceptInvite(ctx context.Context, inviteID string, u User) (User, error)

	CreateSession(ctx context.Context, s NewSession) (Session, error)
	SessionByTokenHash(ctx context.Context, hash []byte) (Session, error)
	ExtendSession(ctx context.Context, id string, expiresAt time.Time) error
	DeleteSessionByTokenHash(ctx context.Context, hash []byte) error
	DeleteExpiredSessions(ctx context.Context) (int64, error)

	// Password reset links ("Esqueci minha senha").
	CreatePasswordReset(ctx context.Context, userID string, hash []byte, expiresAt time.Time, ip string) error
	// PasswordResetEmail is the account of an open (unused, unexpired) link.
	PasswordResetEmail(ctx context.Context, hash []byte) (string, error)
	// ConsumePasswordReset sets the password, spends the person's open links
	// and ends their sessions, atomically.
	ConsumePasswordReset(ctx context.Context, hash []byte, passwordHash string) (User, error)
}
