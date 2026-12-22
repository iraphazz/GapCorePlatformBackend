package notify

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A sale that carries a goal past 50% rings once; past 100%, once more.
// Runs only with CRM_TEST_DATABASE_URL set.
func TestGoalAlertsOnceEach(t *testing.T) {
	dsn := os.Getenv("CRM_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("CRM_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	tag := hex.EncodeToString(b)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var company, admin, seller, pipeline, stage string
	must(db.QueryRow(ctx, `INSERT INTO companies (name, slug) VALUES ('Teste', 'teste-'||$1) RETURNING id::text`, tag).Scan(&company))
	defer func() {
		_, _ = db.Exec(ctx, `DELETE FROM crm_deals WHERE company_id = $1`, company)
		_, _ = db.Exec(ctx, `DELETE FROM crm_pipelines WHERE company_id = $1`, company)
		_, _ = db.Exec(ctx, `DELETE FROM users WHERE company_id = $1`, company)
		_, _ = db.Exec(ctx, `DELETE FROM companies WHERE id = $1`, company)
	}()
	must(db.QueryRow(ctx, `INSERT INTO users (email, name, company_id, role) VALUES ('a-'||$1||'@teste.invalid', 'Admin', $2, 'admin') RETURNING id::text`, tag, company).Scan(&admin))
	must(db.QueryRow(ctx, `INSERT INTO users (email, name, company_id, role) VALUES ('s-'||$1||'@teste.invalid', 'Ana', $2, 'seller') RETURNING id::text`, tag, company).Scan(&seller))
	must(db.QueryRow(ctx, `INSERT INTO crm_pipelines (company_id, name) VALUES ($1, 'Funil') RETURNING id::text`, company).Scan(&pipeline))
	must(db.QueryRow(ctx, `INSERT INTO crm_stages (company_id, pipeline_id, name) VALUES ($1, $2, 'Etapa') RETURNING id::text`, company, pipeline).Scan(&stage))

	s := NewService(db, nil, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now().In(s.brt)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, s.brt).Format(time.DateOnly)
	_, err = db.Exec(ctx, `INSERT INTO crm_goals (company_id, user_id, month, metric, target) VALUES ($1, $2, $3, 'revenue', 100000), ($1, NULL, $3, 'deals', 3)`,
		company, seller, month)
	must(err)

	won := func(cents int64) {
		t.Helper()
		var id string
		must(db.QueryRow(ctx, `INSERT INTO crm_deals (company_id, pipeline_id, stage_id, title, value_cents, owner_id, status, closed_at)
			VALUES ($1, $2, $3, 'Venda', $4, $5, 'won', now()) RETURNING id::text`, company, pipeline, stage, cents, seller).Scan(&id))
		must(pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			out, err := s.goalAlerts(ctx, tx, event{companyID: company, entityType: "deal", entityID: id, typ: "deal.won"})
			_ = out
			return err
		}))
	}
	titles := func(user string) []string {
		rows, err := db.Query(ctx, `SELECT title FROM notifications WHERE user_id = $1 AND kind = 'goal' ORDER BY created_at`, user)
		must(err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		must(err)
		return out
	}

	won(40000) // 40% of Ana's, 1 of 3 team sales
	if len(titles(seller)) != 0 || len(titles(admin)) != 0 {
		t.Fatal("below 50%: nothing")
	}
	won(20000) // 60%, 2 of 3 (66%)
	if got := titles(seller); len(got) != 1 || got[0] != "Você passou de 50% da meta de receita" {
		t.Fatalf("seller 50%%: %v", got)
	}
	if got := titles(admin); len(got) != 1 || got[0] != "A equipe passou de 50% da meta de vendas" {
		t.Fatalf("team 50%% goes to managers: %v", got)
	}
	won(10000) // 70%: nothing new; team 3 of 3: 100%
	if len(titles(seller)) != 1 {
		t.Fatal("50% only once")
	}
	if got := titles(admin); len(got) != 2 || got[1] != "Meta da equipe batida! 100% da meta de vendas" {
		t.Fatalf("team 100%%: %v", got)
	}
	won(50000) // 120%
	if got := titles(seller); len(got) != 2 || got[1] != "Meta batida! Você chegou a 100% da meta de receita 🎉" {
		t.Fatalf("seller 100%%: %v", got)
	}
	won(50000)
	if len(titles(seller)) != 2 || len(titles(admin)) != 2 {
		t.Fatal("100% only once")
	}
}
