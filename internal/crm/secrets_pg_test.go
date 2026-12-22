package crm

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/secret"
)

func testBox(t *testing.T, fill byte) *secret.Box {
	t.Helper()
	b, err := secret.New(bytes.Repeat([]byte{fill}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestStoredCredentialsAreEncrypted(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	tc.pg.WithSecrets(testBox(t, 1))

	raw := func(id string) (cfg map[string]any, signing string) {
		t.Helper()
		if err := tc.pool.QueryRow(ctx, `SELECT config, coalesce(signing_secret, '') FROM crm_integrations WHERE id = $1`, id).Scan(&cfg, &signing); err != nil {
			t.Fatal(err)
		}
		return cfg, signing
	}
	sealed := func(v any) bool { s, _ := v.(string); return secret.IsSealed(s) }

	// Saved: the secrets are sealed in the row; the store gives them back in clear.
	in, err := tc.pg.CreateIntegration(ctx, tc.id, tc.admin.ID, Integration{
		Kind: KindWhatsApp, Name: "Meta", Status: "active", SigningSecret: "assinatura-123",
		Config: map[string]any{"provider": "meta", "phoneNumberId": "555", "accessToken": "EAAG-token", "appSecret": "app-segredo", "verifyToken": "gapcore_v"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if in.Config["accessToken"] != "EAAG-token" || in.Config["appSecret"] != "app-segredo" || in.SigningSecret != "assinatura-123" {
		t.Fatalf("returned in clear: %+v", in)
	}
	cfg, signing := raw(in.ID)
	if !sealed(cfg["accessToken"]) || !sealed(cfg["appSecret"]) || !secret.IsSealed(signing) {
		t.Fatalf("stored sealed: %v %q", cfg, signing)
	}
	if cfg["verifyToken"] != "gapcore_v" || cfg["phoneNumberId"] != "555" {
		t.Fatalf("settings that are shown on screen stay readable: %v", cfg)
	}

	// Changed: still sealed, read back in clear.
	up, err := tc.pg.UpdateIntegration(ctx, tc.id, in.ID, nil, nil, map[string]any{"provider": "custom", "sendUrl": "https://x.test", "sendHeaders": "Authorization: Bearer abc"})
	if err != nil || up.Config["sendHeaders"] != "Authorization: Bearer abc" {
		t.Fatalf("update: %+v %v", up, err)
	}
	if cfg, _ := raw(in.ID); !sealed(cfg["sendHeaders"]) || strings.Contains(cfg["sendHeaders"].(string), "abc") {
		t.Fatalf("headers sealed: %v", cfg)
	}

	// Another key can't read them.
	other := NewPgStore(tc.pool).WithSecrets(testBox(t, 2))
	if _, err := other.Integration(ctx, tc.id, in.ID); err == nil {
		t.Fatal("a different SECRET_KEY must not read the credentials")
	}

	// Google tokens.
	u := tc.sellerA
	if err := tc.pg.saveGoogleAccount(ctx, googleAccount{UserID: u.ID, CompanyID: tc.id, Email: "ana@exemplo.com", Refresh: "1//refresh", Access: "ya29.access"}); err != nil {
		t.Fatal(err)
	}
	var rRefresh, rAccess string
	gRaw := func() {
		t.Helper()
		if err := tc.pool.QueryRow(ctx, `SELECT refresh_token, coalesce(access_token, '') FROM crm_google_accounts WHERE user_id = $1`, u.ID).Scan(&rRefresh, &rAccess); err != nil {
			t.Fatal(err)
		}
	}
	gRaw()
	if !secret.IsSealed(rRefresh) || !secret.IsSealed(rAccess) {
		t.Fatalf("google tokens sealed: %q %q", rRefresh, rAccess)
	}
	if a, err := tc.pg.googleAccount(ctx, tc.id, u.ID); err != nil || a.Refresh != "1//refresh" || a.Access != "ya29.access" {
		t.Fatalf("google read: %+v %v", a, err)
	}
	if err := tc.pg.saveGoogleAccess(ctx, u.ID, "ya29.novo", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if gRaw(); !secret.IsSealed(rAccess) {
		t.Fatal("refreshed access token sealed")
	}
	if a, _ := tc.pg.googleAccount(ctx, tc.id, u.ID); a.Access != "ya29.novo" {
		t.Fatalf("new access: %q", a.Access)
	}

	// Plain text from before: read as is, sealed by SealStoredSecrets, same value after.
	var legacyID string
	if err := tc.pool.QueryRow(ctx, `INSERT INTO crm_integrations (company_id, kind, name, config, signing_secret)
		VALUES ($1, 'webhook_out', 'Antiga', '{"accessToken":"antigo","url":"https://x.test"}', 'assinatura-antiga') RETURNING id::text`, tc.id).Scan(&legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := tc.pool.Exec(ctx, `UPDATE crm_google_accounts SET refresh_token = 'refresh-antigo', access_token = NULL WHERE user_id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
	if l, err := tc.pg.Integration(ctx, tc.id, legacyID); err != nil || l.Config["accessToken"] != "antigo" || l.SigningSecret != "assinatura-antiga" {
		t.Fatalf("legacy read: %+v %v", l, err)
	}
	n, err := tc.pg.sealStored(ctx, tc.id)
	if err != nil || n != 2 {
		t.Fatalf("sealed %d rows, %v (want the legacy integration and the google account)", n, err)
	}
	if cfg, signing := raw(legacyID); !sealed(cfg["accessToken"]) || !secret.IsSealed(signing) || cfg["url"] != "https://x.test" {
		t.Fatalf("legacy sealed: %v %q", cfg, signing)
	}
	if gRaw(); !secret.IsSealed(rRefresh) || rAccess != "" {
		t.Fatalf("legacy google sealed: %q %q", rRefresh, rAccess)
	}
	if l, _ := tc.pg.Integration(ctx, tc.id, legacyID); l.Config["accessToken"] != "antigo" || l.SigningSecret != "assinatura-antiga" {
		t.Fatalf("legacy after sealing: %+v", l)
	}
	if a, _ := tc.pg.googleAccount(ctx, tc.id, u.ID); a.Refresh != "refresh-antigo" {
		t.Fatalf("google after sealing: %+v", a)
	}
	if n, _ := tc.pg.sealStored(ctx, tc.id); n != 0 {
		t.Fatalf("second run seals nothing, got %d", n)
	}

	// Disconnecting gives back the token to revoke at Google.
	if refresh, err := tc.pg.deleteGoogleAccount(ctx, tc.id, u.ID); err != nil || refresh != "refresh-antigo" {
		t.Fatalf("delete: %q %v", refresh, err)
	}
}
