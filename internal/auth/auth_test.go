package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestPasswordHashing(t *testing.T) {
	h, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := VerifyPassword("correct horse battery staple", h); !ok {
		t.Fatal("expected password to verify")
	}
	if ok, _ := VerifyPassword("wrong", h); ok {
		t.Fatal("wrong password verified")
	}
	h2, _ := HashPassword("correct horse battery staple")
	if h == h2 {
		t.Fatal("hashes must be salted")
	}
}

func TestTokenHashIsStable(t *testing.T) {
	tok, hash, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if string(HashToken(tok)) != string(hash) || len(tok) < 40 {
		t.Fatal("token/hash mismatch")
	}
}

func idToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc(b) + ".sig"
}

func TestParseIDToken(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := map[string]any{
		"iss": "https://accounts.google.com", "aud": "client-1", "exp": now.Unix() + 60,
		"sub": "123", "email": "Ana@Example.com", "email_verified": true, "name": "Ana",
	}
	p, err := parseIDToken(idToken(t, good), "client-1", now)
	if err != nil || p.Email != "ana@example.com" || p.Sub != "123" {
		t.Fatalf("got %+v, %v", p, err)
	}

	for name, mutate := range map[string]func(map[string]any){
		"wrong audience": func(c map[string]any) { c["aud"] = "other" },
		"wrong issuer":   func(c map[string]any) { c["iss"] = "https://evil.example" },
		"expired":        func(c map[string]any) { c["exp"] = now.Unix() - 1 },
		"unverified":     func(c map[string]any) { c["email_verified"] = false },
	} {
		c := map[string]any{}
		for k, v := range good {
			c[k] = v
		}
		mutate(c)
		if _, err := parseIDToken(idToken(t, c), "client-1", now); !errors.Is(err, ErrGoogleRejected) {
			t.Errorf("%s: expected rejection, got %v", name, err)
		}
	}
}

func newTestService(g GoogleVerifier) (*Service, *memStore) {
	st := newMemStore()
	return NewService(st, g, ServiceConfig{
		SessionTTL:      30 * 24 * time.Hour,
		SessionTTLShort: 12 * time.Hour,
	}), st
}

func TestLoginFlow(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(nil)
	if _, err := svc.CreatePasswordUser(ctx, testCompany, RoleAdmin, "Davi.Teixeira@GapCore.com", "", "s3nha-forte"); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Login(ctx, "davi.teixeira@gapcore.com", "errada", false, Client{}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := svc.Login(ctx, "ninguem@gapcore.com", "x", false, Client{}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("unknown user: %v", err)
	}

	iss, err := svc.Login(ctx, " DAVI.TEIXEIRA@gapcore.com ", "s3nha-forte", true, Client{})
	if err != nil {
		t.Fatal(err)
	}
	if iss.User.Name != "Davi Teixeira" || !iss.Session.Persistent || iss.User.Role != RoleAdmin {
		t.Fatalf("unexpected issue: %+v", iss)
	}

	u, _, _, err := svc.Authenticate(ctx, iss.Token)
	if err != nil || u.ID != iss.User.ID {
		t.Fatalf("authenticate: %v", err)
	}
	if err := svc.Logout(ctx, iss.Token); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := svc.Authenticate(ctx, iss.Token); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("after logout: %v", err)
	}
}

func TestCreateUserRejectsBadRole(t *testing.T) {
	svc, _ := newTestService(nil)
	if _, err := svc.CreatePasswordUser(context.Background(), testCompany, "owner", "a@b.co", "A", "12345678"); err == nil {
		t.Fatal("expected invalid role error")
	}
}

func TestSessionSlides(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(nil)
	svc.CreatePasswordUser(ctx, testCompany, RoleSeller, "a@b.co", "A", "12345678")
	iss, _ := svc.Login(ctx, "a@b.co", "12345678", false, Client{})

	// 5 hours later: under 3/4 of the 12h lifetime left → extended.
	svc.now = func() time.Time { return time.Now().Add(5 * time.Hour) }
	_, sess, extended, err := svc.Authenticate(ctx, iss.Token)
	if err != nil || !extended || !sess.ExpiresAt.After(iss.Session.ExpiresAt) {
		t.Fatalf("expected sliding extension, got extended=%v err=%v", extended, err)
	}
}

func TestDisabledUserLosesSession(t *testing.T) {
	ctx := context.Background()
	svc, st := newTestService(nil)
	u, _ := svc.CreatePasswordUser(ctx, testCompany, RoleSeller, "a@b.co", "A", "12345678")
	iss, _ := svc.Login(ctx, "a@b.co", "12345678", false, Client{})

	u.Status = "disabled"
	st.users[u.ID] = u
	if _, _, _, err := svc.Authenticate(ctx, iss.Token); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("disabled user still authenticated: %v", err)
	}
	if _, err := svc.Login(ctx, "a@b.co", "12345678", false, Client{}); !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("disabled user logged in: %v", err)
	}
}

func TestAccessFollowsRole(t *testing.T) {
	ctx := context.Background()
	svc, _ := newTestService(nil)
	seller, _ := svc.CreatePasswordUser(ctx, testCompany, RoleSeller, "v@b.co", "V", "12345678")
	manager, _ := svc.CreatePasswordUser(ctx, testCompany, RoleManager, "g@b.co", "G", "12345678")

	_, mods, err := svc.Access(ctx, seller)
	if err != nil || !slices.Equal(mods, []string{ModuleCRM}) {
		t.Fatalf("seller modules: %v %v", mods, err)
	}
	_, mods, _ = svc.Access(ctx, manager)
	if !slices.Equal(mods, []string{ModuleCRM, ModuleProspect}) {
		t.Fatalf("manager modules: %v", mods)
	}
	if ok, _ := svc.CanUse(ctx, seller, ModuleProspect); ok {
		t.Fatal("seller must not use prospect")
	}
	if ok, _ := svc.CanUse(ctx, manager, ModuleSocial); ok {
		t.Fatal("company has no social module")
	}
}

func TestAcceptInvite(t *testing.T) {
	ctx := context.Background()
	svc, st := newTestService(nil)
	st.addInvite("nova@gapcore.com", RoleManager, "tok", time.Now().Add(time.Hour))
	st.addInvite("velha@gapcore.com", RoleSeller, "old", time.Now().Add(-time.Hour))

	if _, err := svc.PreviewInvite(ctx, "old"); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("expired invite: %v", err)
	}
	inv, err := svc.PreviewInvite(ctx, "tok")
	if err != nil || inv.Email != "nova@gapcore.com" || inv.Role != RoleManager {
		t.Fatalf("preview: %+v %v", inv, err)
	}
	if _, err := svc.AcceptInvite(ctx, "tok", "Nova", "curta", false, Client{}); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("weak password: %v", err)
	}
	iss, err := svc.AcceptInvite(ctx, "tok", "  Nova Pessoa ", "s3nha-forte", true, Client{})
	if err != nil || iss.User.Name != "Nova Pessoa" || iss.User.Role != RoleManager || iss.User.CompanyID != testCompany {
		t.Fatalf("accept: %+v %v", iss, err)
	}
	if _, err := svc.Login(ctx, "nova@gapcore.com", "s3nha-forte", false, Client{}); err != nil {
		t.Fatalf("login after accept: %v", err)
	}
	if _, err := svc.AcceptInvite(ctx, "tok", "Outra", "s3nha-forte", false, Client{}); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("invite reused: %v", err)
	}
}

func TestGoogleSignIn(t *testing.T) {
	ctx := context.Background()
	p := GoogleProfile{Sub: "g-1", Email: "ana@empresa.com", Name: "Ana Lima", Picture: "https://img"}

	// Unknown account without an invitation: refused.
	svc, st := newTestService(fakeGoogle{profile: p})
	if _, err := svc.LoginGoogle(ctx, "code", false, Client{}); !errors.Is(err, ErrGoogleNotAllowed) {
		t.Fatalf("expected not allowed, got %v", err)
	}
	// Invited: joins the inviting company with the invited role.
	st.addInvite("ana@empresa.com", RoleSeller, "tok", time.Now().Add(time.Hour))
	iss, err := svc.LoginGoogle(ctx, "code", false, Client{})
	if err != nil || iss.User.Name != "Ana Lima" || iss.Session.Method != MethodGoogle ||
		iss.User.Role != RoleSeller || iss.User.CompanyID != testCompany {
		t.Fatalf("invite signup: %+v %v", iss, err)
	}

	// Existing password account with the same e-mail gets linked, not duplicated.
	svc2, st2 := newTestService(fakeGoogle{profile: p})
	existing, _ := svc2.CreatePasswordUser(ctx, testCompany, RoleAdmin, "ana@empresa.com", "Ana", "12345678")
	iss, err = svc2.LoginGoogle(ctx, "code", false, Client{})
	if err != nil || iss.User.ID != existing.ID || st2.users[existing.ID].GoogleSub != "g-1" {
		t.Fatalf("link: %+v %v", iss, err)
	}

	// No Google configured.
	svc3, _ := newTestService(nil)
	if _, err := svc3.LoginGoogle(ctx, "code", false, Client{}); !errors.Is(err, ErrGoogleUnavailable) {
		t.Fatalf("expected unavailable, got %v", err)
	}
}
