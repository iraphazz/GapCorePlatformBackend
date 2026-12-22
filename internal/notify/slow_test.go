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

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWaited(t *testing.T) {
	for d, want := range map[time.Duration]string{
		20 * time.Second:  "menos de 1 min",
		35 * time.Minute:  "35 min",
		125 * time.Minute: "2 h",
		30 * time.Hour:    "1 dia",
		80 * time.Hour:    "3 dias",
	} {
		if got := Waited(d); got != want {
			t.Errorf("Waited(%v) = %q, want %q", d, got, want)
		}
	}
	if Link("conversation", "c1") != "crm/conversas-c1" {
		t.Fatal("conversation link")
	}
}

// A client waiting longer than the company's limit is announced once per
// wait: to the responsável, or to the managers when nobody has it.
// Runs only with CRM_TEST_DATABASE_URL set.
func TestSlowRepliesOncePerWait(t *testing.T) {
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
	var company, admin, seller, mine, nobody string
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.QueryRow(ctx, `INSERT INTO companies (name, slug) VALUES ('Teste', 'teste-'||$1) RETURNING id::text`, tag).Scan(&company))
	defer func() {
		_, _ = db.Exec(ctx, `DELETE FROM users WHERE company_id = $1`, company)
		_, _ = db.Exec(ctx, `DELETE FROM companies WHERE id = $1`, company)
	}()
	must(db.QueryRow(ctx, `INSERT INTO users (email, name, company_id, role) VALUES ('a-'||$1||'@teste.invalid', 'Admin', $2, 'admin') RETURNING id::text`, tag, company).Scan(&admin))
	must(db.QueryRow(ctx, `INSERT INTO users (email, name, company_id, role) VALUES ('s-'||$1||'@teste.invalid', 'Ana', $2, 'seller') RETURNING id::text`, tag, company).Scan(&seller))
	must(db.QueryRow(ctx, `INSERT INTO crm_contacts (company_id, name) VALUES ($1, 'Renata') RETURNING id::text`, company).Scan(&mine))
	must(db.QueryRow(ctx, `INSERT INTO crm_contacts (company_id, name) VALUES ($1, 'Lead novo') RETURNING id::text`, company).Scan(&nobody))
	_, err = db.Exec(ctx, `INSERT INTO crm_conversations (company_id, contact_id, assigned_to, last_message_at, last_in_at, last_direction, last_preview, waiting_since)
		VALUES ($1, $2, $3, now() - interval '40 minutes', now() - interval '40 minutes', 'in', 'Oi?', now() - interval '40 minutes'),
		       ($1, $4, NULL, now() - interval '10 minutes', now() - interval '10 minutes', 'in', 'Olá', now() - interval '10 minutes')`,
		company, mine, seller, nobody)
	must(err)

	s := NewService(db, nil, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
	count := func(user string) int {
		var n int
		must(db.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE user_id = $1 AND kind = 'waiting'`, user).Scan(&n))
		return n
	}
	must(s.slowReplies(ctx))
	must(s.slowReplies(ctx))
	if count(seller) != 1 || count(admin) != 0 {
		t.Fatalf("40 min > 30: one alert for the seller, got seller=%d admin=%d", count(seller), count(admin))
	}
	var title string
	must(db.QueryRow(ctx, `SELECT title FROM notifications WHERE user_id = $1 AND kind = 'waiting'`, seller).Scan(&title))
	if title != "Renata está sem resposta há 40 min" {
		t.Fatalf("title = %q", title)
	}

	// A stricter company limit catches the unassigned one: managers hear of it.
	_, err = db.Exec(ctx, `INSERT INTO crm_settings (company_id, reply_alert_minutes) VALUES ($1, 5)`, company)
	must(err)
	must(s.slowReplies(ctx))
	if count(admin) != 1 {
		t.Fatalf("unassigned conversation should go to the admin, got %d", count(admin))
	}

	// The client was answered and wrote again: a new wait, a new alert.
	_, err = db.Exec(ctx, `UPDATE crm_conversations SET waiting_since = now() - interval '6 minutes', waiting_alerted_at = NULL WHERE contact_id = $1`, mine)
	must(err)
	must(s.slowReplies(ctx))
	if count(seller) != 2 {
		t.Fatalf("new wait should alert again, got %d", count(seller))
	}

	// Turned off: nothing more.
	_, err = db.Exec(ctx, `UPDATE crm_settings SET reply_alert_minutes = 0 WHERE company_id = $1;`, company)
	must(err)
	_, err = db.Exec(ctx, `UPDATE crm_conversations SET waiting_alerted_at = NULL WHERE company_id = $1`, company)
	must(err)
	must(s.slowReplies(ctx))
	if count(seller) != 2 || count(admin) != 1 {
		t.Fatal("0 minutes turns the alert off")
	}
}
