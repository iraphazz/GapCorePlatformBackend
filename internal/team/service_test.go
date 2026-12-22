package team

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
)

// memStore implements only what the service rules below exercise.
type memStore struct {
	Store
	accounts []string
	upserts  []NewInvitation
	updated  []string
	roles    []auth.Role
}

func (m *memStore) CompanyName(context.Context, string) (string, error) { return "GapCore", nil }

func (m *memStore) EmailHasAccount(_ context.Context, email string) (bool, error) {
	return slices.Contains(m.accounts, email), nil
}

func (m *memStore) UpsertInvitation(_ context.Context, n NewInvitation) (Invitation, error) {
	m.upserts = append(m.upserts, n)
	return Invitation{ID: "i1", Email: n.Email, Role: n.Role, ExpiresAt: n.ExpiresAt}, nil
}

func (m *memStore) UpdateMember(_ context.Context, _, id string, _ MemberChange) (Member, error) {
	m.updated = append(m.updated, id)
	return Member{ID: id}, nil
}

func (m *memStore) SetModuleRoles(_ context.Context, _, module string, roles []auth.Role) (ModuleAccess, error) {
	m.roles = roles
	return ModuleAccess{Module: module, Roles: roles}, nil
}

type fakeMail struct{ sent []mail.Message }

func (f *fakeMail) Enabled() bool { return true }

func (f *fakeMail) Send(_ context.Context, m mail.Message) error {
	f.sent = append(f.sent, m)
	return nil
}

var admin = auth.User{ID: "u1", CompanyID: "c1", Role: auth.RoleAdmin, Name: "Davi"}

func TestInvite(t *testing.T) {
	ctx := context.Background()
	st := &memStore{accounts: []string{"ja@gapcore.com"}}
	m := &fakeMail{}
	svc := NewService(st, m, "http://localhost:5173/")

	if _, err := svc.Invite(ctx, admin, "sem-arroba", auth.RoleSeller); !errors.Is(err, ErrInvalidEmail) {
		t.Fatalf("bad e-mail: %v", err)
	}
	if _, err := svc.Invite(ctx, admin, "x@gapcore.com", "owner"); !errors.Is(err, ErrInvalidRole) {
		t.Fatalf("bad role: %v", err)
	}
	if _, err := svc.Invite(ctx, admin, "JA@gapcore.com", auth.RoleSeller); !errors.Is(err, ErrEmailHasAccount) {
		t.Fatalf("existing account: %v", err)
	}

	sent, err := svc.Invite(ctx, admin, " Nova@GapCore.com ", auth.RoleManager)
	if err != nil || !sent.EmailSent {
		t.Fatalf("invite: %+v %v", sent, err)
	}
	if !strings.HasPrefix(sent.Link, "http://localhost:5173/#/convite/") {
		t.Fatalf("link: %s", sent.Link)
	}
	n := st.upserts[0]
	if n.Email != "nova@gapcore.com" || n.CompanyID != "c1" || n.InvitedBy != "u1" || time.Until(n.ExpiresAt) < 6*24*time.Hour {
		t.Fatalf("stored invitation: %+v", n)
	}
	// The token travels only in the link; the store gets its hash.
	token := strings.TrimPrefix(sent.Link, "http://localhost:5173/#/convite/")
	if string(auth.HashToken(token)) != string(n.TokenHash) {
		t.Fatal("stored hash does not match the link token")
	}
	if len(m.sent) != 1 || m.sent[0].To != "nova@gapcore.com" || !strings.Contains(m.sent[0].Text, sent.Link) {
		t.Fatalf("e-mail: %+v", m.sent)
	}
}

func TestCannotChangeYourself(t *testing.T) {
	st := &memStore{}
	svc := NewService(st, &fakeMail{}, "")
	disabled := "disabled"
	if _, err := svc.UpdateMember(context.Background(), admin, admin.ID, MemberChange{Status: &disabled}); !errors.Is(err, ErrSelfChange) {
		t.Fatalf("self change: %v", err)
	}
	bad := "deleted"
	if _, err := svc.UpdateMember(context.Background(), admin, "u2", MemberChange{Status: &bad}); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("bad status: %v", err)
	}
	if _, err := svc.UpdateMember(context.Background(), admin, "u2", MemberChange{Status: &disabled}); err != nil || st.updated[0] != "u2" {
		t.Fatalf("disable other: %v", err)
	}
}

func TestModuleRolesAlwaysIncludeAdmin(t *testing.T) {
	st := &memStore{}
	svc := NewService(st, &fakeMail{}, "")
	if _, err := svc.SetModuleRoles(context.Background(), admin, "crm", []auth.Role{auth.RoleSeller, auth.RoleSeller}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.roles, []auth.Role{auth.RoleAdmin, auth.RoleSeller}) {
		t.Fatalf("roles: %v", st.roles)
	}
	if _, err := svc.SetModuleRoles(context.Background(), admin, "crm", []auth.Role{"root"}); !errors.Is(err, ErrInvalidRole) {
		t.Fatalf("bad role: %v", err)
	}
}
