package crm

// Helpers for tests that need a real Postgres. They run only with
// CRM_TEST_DATABASE_URL set (e.g. the dev database):
//
//	CRM_TEST_DATABASE_URL=postgres://gapcore:gapcore-dev@localhost:5433/gapcore?sslmode=disable go test ./internal/crm
//
// Each test gets a throwaway company (with an admin and two sellers) that is
// deleted, with everything in it, when the test ends.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

type testCompany struct {
	pool    *pgxpool.Pool
	svc     *Service
	pg      *PgStore
	id      string
	admin   auth.User
	sellerA auth.User
	sellerB auth.User
}

func newTestCompany(t *testing.T) *testCompany {
	t.Helper()
	dsn := os.Getenv("CRM_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("CRM_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	tag := hex.EncodeToString(b)
	tc := &testCompany{pool: pool}
	if err := pool.QueryRow(ctx, `INSERT INTO companies (name, slug) VALUES ('Teste '||$1, 'teste-'||$1) RETURNING id::text`, tag).Scan(&tc.id); err != nil {
		t.Fatal(err)
	}
	mk := func(role auth.Role, name string) auth.User {
		u := auth.User{CompanyID: tc.id, Role: role, Name: name}
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, name, company_id, role) VALUES ($1, $2, $3, $4) RETURNING id::text`,
			name+"-"+tag+"@teste.invalid", name, tc.id, string(role)).Scan(&u.ID); err != nil {
			t.Fatal(err)
		}
		return u
	}
	tc.admin = mk(auth.RoleAdmin, "Admin")
	tc.sellerA = mk(auth.RoleSeller, "Ana")
	tc.sellerB = mk(auth.RoleSeller, "Bruno")
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM crm_events WHERE company_id = $1`, tc.id)
		_, _ = pool.Exec(ctx, `DELETE FROM crm_deals WHERE company_id = $1`, tc.id)
		_, _ = pool.Exec(ctx, `DELETE FROM crm_pipelines WHERE company_id = $1`, tc.id)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE company_id = $1`, tc.id)
		if _, err := pool.Exec(ctx, `DELETE FROM companies WHERE id = $1`, tc.id); err != nil {
			t.Errorf("cleanup: %v", err)
		}
		pool.Close()
	})
	tc.pg = NewPgStore(pool)
	tc.svc = NewService(tc.pg, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).
		WithIntegrations(tc.pg, IntegrationConfig{AppURL: "http://localhost:5173", AllowPrivateTargets: true}).
		WithWhatsApp(tc.pg, WhatsAppConfig{})
	if err := tc.pg.EnsureDefaults(ctx, tc.id); err != nil {
		t.Fatal(err)
	}
	return tc
}

// contact creates a contact owned by owner ("" = nobody).
func (tc *testCompany) contact(t *testing.T, name, phone, owner string) string {
	t.Helper()
	f := ContactFields{Name: &name, Phone: &phone}
	if owner != "" {
		f.OwnerID = &owner
	}
	c, err := tc.pg.CreateContact(context.Background(), tc.id, Actor{Name: "teste"}, f)
	if err != nil {
		t.Fatal(err)
	}
	return c.ID
}
