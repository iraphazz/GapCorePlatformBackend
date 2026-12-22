package crm

// End-to-end Google Agenda sync against a fake Google and a real Postgres.
// Runs only with CRM_TEST_DATABASE_URL set (e.g. the dev database):
//
//	CRM_TEST_DATABASE_URL=postgres://gapcore:gapcore-dev@localhost:5433/gapcore?sslmode=disable go test ./internal/crm -run GoogleSync

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

type fakeGoogle struct {
	mu     sync.Mutex
	calls  []string
	bodies []map[string]any
	events map[string]bool
}

func (f *fakeGoogle) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	var body map[string]any
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		_ = json.Unmarshal(b, &body)
	}
	f.bodies = append(f.bodies, body)
	switch {
	case r.URL.Path == "/token":
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3600})
	case r.Method == http.MethodPost:
		f.events["ev1"] = true
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ev1", "htmlLink": "https://calendar.google.com/ev1", "hangoutLink": "https://meet.google.com/abc-defg-hij"})
	case r.Method == http.MethodPatch:
		if !f.events["ev1"] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "ev1", "htmlLink": "https://calendar.google.com/ev1", "hangoutLink": "https://meet.google.com/abc-defg-hij"})
	case r.Method == http.MethodDelete:
		delete(f.events, "ev1")
		w.WriteHeader(http.StatusNoContent)
	}
}

func TestGoogleSyncEndToEnd(t *testing.T) {
	dsn := os.Getenv("CRM_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("CRM_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var u auth.User
	if err := pool.QueryRow(ctx, `SELECT id::text, company_id::text, email::text FROM users WHERE role = 'admin' ORDER BY created_at LIMIT 1`).
		Scan(&u.ID, &u.CompanyID, &u.Email); err != nil {
		t.Skip("no admin user: ", err)
	}
	u.Role = auth.RoleAdmin
	// Keep any real connection of this user out of the way.
	if _, err := pool.Exec(ctx, `DELETE FROM crm_google_accounts WHERE user_id = $1 AND refresh_token = 'test-refresh'`, u.ID); err != nil {
		t.Fatal(err)
	}
	var real int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM crm_google_accounts WHERE user_id = $1`, u.ID).Scan(&real)
	if real > 0 {
		t.Skip("user has a real Google connection; not touching it")
	}

	fg := &fakeGoogle{events: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(fg.handler))
	defer srv.Close()

	store := NewPgStore(pool)
	s := NewService(store, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).WithGoogle("cid", "secret")
	s.intCfg.AppURL = "http://localhost:5173"
	s.google.tokenURL, s.google.apiBase = srv.URL+"/token", srv.URL

	if err := store.saveGoogleAccount(ctx, googleAccount{UserID: u.ID, CompanyID: u.CompanyID, Email: "eu@exemplo.com", Refresh: "test-refresh"}); err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, `DELETE FROM crm_google_accounts WHERE user_id = $1 AND refresh_token = 'test-refresh'`, u.ID) //nolint:errcheck

	on, meet := true, true
	title, due, dur := "QA reunião Google", time.Now().Add(48*time.Hour).Format(time.RFC3339), 50
	guests := []string{"cliente@exemplo.com"}
	task, err := s.CreateTask(ctx, u, TaskFields{Kind: strPtr("meeting"), Title: &title, DueAt: &due, DurationMin: &dur, Calendar: &on, Meet: &meet, Guests: &guests})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Exec(ctx, `DELETE FROM crm_tasks WHERE id = $1`, task.ID) //nolint:errcheck
	if task.Warning != "" || task.Calendar == nil || task.Calendar.MeetURL == "" || len(task.Calendar.Attendees) != 1 {
		t.Fatalf("create: warning=%q calendar=%+v calls=%v", task.Warning, task.Calendar, fg.calls)
	}
	ev := fg.bodies[len(fg.bodies)-1]
	if ev["summary"] != title || !strings.Contains(fg.calls[len(fg.calls)-1], "sendUpdates=all") || ev["conferenceData"] == nil {
		t.Fatalf("event body %v / call %s", ev, fg.calls[len(fg.calls)-1])
	}

	// Reload: the event is remembered.
	got, err := s.task(ctx, u, task.ID)
	if err != nil || got.Calendar == nil || got.Calendar.URL != "https://calendar.google.com/ev1" {
		t.Fatalf("reload: %+v %v", got.Calendar, err)
	}

	// Reschedule: PATCH, Meet kept (no new createRequest).
	newDue := time.Now().Add(72 * time.Hour).Format(time.RFC3339)
	upd, err := s.UpdateTask(ctx, u, task.ID, TaskFields{DueAt: &newDue})
	if err != nil || upd.Warning != "" {
		t.Fatalf("update: %v %q", err, upd.Warning)
	}
	if last := fg.calls[len(fg.calls)-1]; !strings.HasPrefix(last, "PATCH ") {
		t.Fatalf("want PATCH, got %s", last)
	}
	if _, ok := fg.bodies[len(fg.bodies)-1]["conferenceData"]; ok {
		t.Fatal("rescheduling must not touch the Meet room")
	}

	// Completing doesn't call Google.
	n := len(fg.calls)
	done := true
	if _, err := s.UpdateTask(ctx, u, task.ID, TaskFields{Done: &done}); err != nil || len(fg.calls) != n {
		t.Fatalf("complete called google: %v %v", err, fg.calls[n:])
	}

	// Delete: event removed; restore: recreated.
	if err := s.SetTaskDeleted(ctx, u, task.ID, true); err != nil {
		t.Fatal(err)
	}
	if last := fg.calls[len(fg.calls)-1]; !strings.HasPrefix(last, "DELETE ") || fg.events["ev1"] {
		t.Fatalf("delete: %s", last)
	}
	if err := s.SetTaskDeleted(ctx, u, task.ID, false); err != nil {
		t.Fatal(err)
	}
	if last := fg.calls[len(fg.calls)-1]; !strings.HasPrefix(last, "POST ") || !fg.events["ev1"] {
		t.Fatalf("restore: %s", last)
	}

	// "Só no CRM": the event goes away.
	off := false
	upd, err = s.UpdateTask(ctx, u, task.ID, TaskFields{Calendar: &off})
	if err != nil || upd.Calendar != nil || fg.events["ev1"] {
		t.Fatalf("calendar off: %v %+v", err, upd.Calendar)
	}
}

func strPtr(s string) *string { return &s }
