package crm

// Tarefas (atividades): ligar, mandar WhatsApp, e-mail, reunião, visita ou
// uma tarefa qualquer, com data e hora, ligada a uma negociação, contato ou
// empresa. Sellers see and change only their own; managers see everyone's.

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

var taskKinds = map[string]string{
	"task": "Tarefa", "call": "Ligação", "whatsapp": "WhatsApp", "email": "E-mail", "meeting": "Reunião", "visit": "Visita",
}

type Task struct {
	ID           string      `json:"id"`
	Kind         string      `json:"kind"`
	Title        string      `json:"title"`
	Notes        string      `json:"notes,omitempty"`
	DueAt        time.Time   `json:"dueAt"`
	DurationMin  *int        `json:"durationMin"`
	DoneAt       *time.Time  `json:"doneAt"`
	Deal         *Ref        `json:"deal"`
	Contact      *ContactRef `json:"contact"`
	Organization *Ref        `json:"organization"`
	Owner        *Person     `json:"owner"`
	CreatedAt    time.Time   `json:"createdAt"`
	// Calendar: the event in the owner's Google Agenda, if any.
	Calendar *TaskEvent `json:"calendar"`
	// Warning: saved, but something on the side (Google Agenda) didn't go through.
	Warning string `json:"warning,omitempty"`

	googleUser, eventID, meetURL string
	attendees                    []string
}

// TaskFields: nil = keep; "" clears the optional links.
type TaskFields struct {
	Kind           *string `json:"kind"`
	Title          *string `json:"title"`
	Notes          *string `json:"notes"`
	DueAt          *string `json:"dueAt"` // RFC 3339
	DurationMin    *int    `json:"durationMin"`
	DealID         *string `json:"dealId"`
	ContactID      *string `json:"contactId"`
	OrganizationID *string `json:"organizationId"`
	OwnerID        *string `json:"ownerId"`
	Done           *bool   `json:"done"`

	// Google Agenda: also put it in the owner's agenda, with a Meet link,
	// inviting the contact and other guests by e-mail. nil = keep as is.
	Calendar      *bool     `json:"calendar"`
	Meet          *bool     `json:"meet"`
	InviteContact *bool     `json:"inviteContact"`
	Guests        *[]string `json:"guests"`
}

type TaskFilter struct {
	OwnerID, DealID, ContactID, OrganizationID string
	// When: open (default) | overdue | today | week | upcoming | done | all
	When  string
	Limit int
}

type TaskSummary struct {
	Overdue  int `json:"overdue"`
	Today    int `json:"today"`
	Upcoming int `json:"upcoming"`
}

/* ── Store ──────────────────────────────────────────────────────────────── */

const taskSelect = `
	SELECT t.id::text, t.kind, t.title, coalesce(t.notes, ''), t.due_at, t.duration_min, t.done_at,
	       d.id::text, d.title, c.id::text, c.name, c.phone, c.email::text, o.id::text, o.name,
	       u.id::text, u.name, u.picture_url, t.created_at,
	       coalesce(t.google_user_id::text, ''), coalesce(t.google_event_id, ''), coalesce(t.google_event_url, ''),
	       coalesce(t.meet_url, ''), t.attendees
	FROM crm_tasks t
	LEFT JOIN crm_deals d ON d.id = t.deal_id AND d.deleted_at IS NULL
	LEFT JOIN crm_contacts c ON c.id = t.contact_id AND c.deleted_at IS NULL
	LEFT JOIN crm_organizations o ON o.id = t.organization_id AND o.deleted_at IS NULL
	LEFT JOIN users u ON u.id = t.owner_id`

func scanTask(row pgx.Row) (Task, error) {
	var t Task
	var dID, dTitle, cID, cName, cPhone, cEmail, oID, oName, uID, uName, uPic *string
	var eventURL string
	err := row.Scan(&t.ID, &t.Kind, &t.Title, &t.Notes, &t.DueAt, &t.DurationMin, &t.DoneAt,
		&dID, &dTitle, &cID, &cName, &cPhone, &cEmail, &oID, &oName, &uID, &uName, &uPic, &t.CreatedAt,
		&t.googleUser, &t.eventID, &eventURL, &t.meetURL, &t.attendees)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	if t.attendees == nil {
		t.attendees = []string{}
	}
	if t.eventID != "" {
		t.Calendar = &TaskEvent{UserID: t.googleUser, URL: eventURL, MeetURL: t.meetURL, Attendees: t.attendees}
	}
	t.Deal = refOf(dID, dTitle)
	if cID != nil {
		t.Contact = &ContactRef{ID: *cID, Name: str(cName), Phone: str(cPhone), Email: str(cEmail)}
	}
	t.Organization = refOf(oID, oName)
	t.Owner = person(uID, uName, uPic)
	return t, err
}

func dayBounds() (time.Time, time.Time) {
	now := time.Now().In(brt)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, brt)
	return start, start.Add(24 * time.Hour)
}

func (s *PgStore) Tasks(ctx context.Context, companyID string, f TaskFilter) ([]Task, error) {
	var w setList
	where := []string{"t.company_id = " + w.arg(companyID), "t.deleted_at IS NULL"}
	for _, x := range []struct{ col, v string }{{"t.owner_id", f.OwnerID}, {"t.deal_id", f.DealID}, {"t.contact_id", f.ContactID}, {"t.organization_id", f.OrganizationID}} {
		if x.v != "" {
			where = append(where, x.col+" = "+w.arg(x.v))
		}
	}
	start, end := dayBounds()
	order := "t.due_at"
	switch f.When {
	case "overdue":
		where = append(where, "t.done_at IS NULL", "t.due_at < "+w.arg(time.Now()))
	case "today":
		where = append(where, "t.done_at IS NULL", "t.due_at >= "+w.arg(start), "t.due_at < "+w.arg(end))
	case "week":
		where = append(where, "t.done_at IS NULL", "t.due_at < "+w.arg(start.AddDate(0, 0, 7)))
	case "upcoming":
		where = append(where, "t.done_at IS NULL", "t.due_at >= "+w.arg(end))
	case "done":
		where = append(where, "t.done_at IS NOT NULL")
		order = "t.done_at DESC"
	case "all":
		order = "(t.done_at IS NOT NULL), t.due_at"
	default:
		where = append(where, "t.done_at IS NULL")
	}
	rows, err := s.db.Query(ctx, taskSelect+" WHERE "+strings.Join(where, " AND ")+" ORDER BY "+order+" LIMIT "+w.arg(f.Limit), w.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Task, error) { return scanTask(r) })
}

func (s *PgStore) TaskSummary(ctx context.Context, companyID, ownerID string) (TaskSummary, error) {
	_, end := dayBounds()
	var t TaskSummary
	err := s.db.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE due_at < now()),
		count(*) FILTER (WHERE due_at >= now() AND due_at < $3),
		count(*) FILTER (WHERE due_at >= $3)
		FROM crm_tasks WHERE company_id = $1 AND done_at IS NULL AND deleted_at IS NULL AND ($2 = '' OR owner_id::text = $2)`, companyID, ownerID, end).Scan(&t.Overdue, &t.Today, &t.Upcoming)
	return t, err
}

func getTask(ctx context.Context, q querier, companyID, id string) (Task, error) {
	return scanTask(q.QueryRow(ctx, taskSelect+` WHERE t.company_id = $1 AND t.id = $2 AND t.deleted_at IS NULL`, companyID, id))
}

func (s *PgStore) Task(ctx context.Context, companyID, id string) (Task, error) {
	return getTask(ctx, s.db, companyID, id)
}

// taskParent is where a task's events show up: its deal, else contact, else company.
func taskParent(t Task) (string, string) {
	switch {
	case t.Deal != nil:
		return "deal", t.Deal.ID
	case t.Contact != nil:
		return "contact", t.Contact.ID
	case t.Organization != nil:
		return "organization", t.Organization.ID
	}
	return "task", t.ID
}

func emitTask(ctx context.Context, q querier, companyID string, a Actor, t Task, typ string, extra map[string]any) error {
	data := map[string]any{"target": t.Title, "taskId": t.ID, "kind": t.Kind, "dueAt": t.DueAt}
	for k, v := range extra {
		data[k] = v
	}
	et, eid := taskParent(t)
	if err := emit(ctx, q, companyID, a, et, eid, typ, data); err != nil {
		return err
	}
	// A deal's task also shows in its contact's history.
	if et == "deal" && t.Contact != nil {
		return emit(ctx, q, companyID, a, "contact", t.Contact.ID, typ, data)
	}
	return nil
}

func (s *PgStore) CreateTask(ctx context.Context, companyID string, a Actor, f TaskFields, due time.Time) (Task, error) {
	var out Task
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		dealID, contactID, orgID := str(f.DealID), str(f.ContactID), str(f.OrganizationID)
		if dealID != "" {
			// The deal brings its client along.
			var c, o *string
			err := tx.QueryRow(ctx, `SELECT contact_id::text, organization_id::text FROM crm_deals
				WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL`, dealID, companyID).Scan(&c, &o)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidRef
			} else if err != nil {
				return err
			}
			if contactID == "" {
				contactID = str(c)
			}
			if orgID == "" {
				orgID = str(o)
			}
		}
		for _, c := range []struct{ table, id string }{{"crm_contacts", contactID}, {"crm_organizations", orgID}, {"users", str(f.OwnerID)}} {
			if c.id != "" {
				if err := belongs(ctx, tx, c.table, companyID, c.id); err != nil {
					return err
				}
			}
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO crm_tasks (company_id, deal_id, contact_id, organization_id, owner_id, kind, title, notes,
			due_at, duration_min, done_at, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, CASE WHEN $11 THEN now() END, $12) RETURNING id::text`,
			companyID, nz(&dealID), nz(&contactID), nz(&orgID), nz(f.OwnerID), str(f.Kind), str(f.Title), nz(f.Notes),
			due, f.DurationMin, f.Done != nil && *f.Done, nz(&a.UserID)).Scan(&id)
		if err != nil {
			return err
		}
		if out, err = getTask(ctx, tx, companyID, id); err != nil {
			return err
		}
		return emitTask(ctx, tx, companyID, a, out, "task.created", nil)
	})
	return out, err
}

func (s *PgStore) UpdateTask(ctx context.Context, companyID string, a Actor, id string, f TaskFields, due *time.Time) (Task, error) {
	var out Task
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		cur, err := scanTask(tx.QueryRow(ctx, taskSelect+` WHERE t.company_id = $1 AND t.id = $2 AND t.deleted_at IS NULL FOR UPDATE OF t`, companyID, id))
		if err != nil {
			return err
		}
		var set setList
		for _, x := range []struct {
			col string
			v   *string
			opt bool
		}{{"kind", f.Kind, false}, {"title", f.Title, false}, {"notes", f.Notes, true}} {
			if x.v != nil {
				if x.opt {
					set.add(x.col, nz(x.v))
				} else {
					set.add(x.col, *x.v)
				}
			}
		}
		for _, l := range []struct {
			col, table string
			v          *string
		}{{"deal_id", "", f.DealID}, {"contact_id", "crm_contacts", f.ContactID}, {"organization_id", "crm_organizations", f.OrganizationID}, {"owner_id", "users", f.OwnerID}} {
			if l.v == nil {
				continue
			}
			if *l.v != "" {
				if l.table == "" {
					var ok bool
					if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_deals WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`, *l.v, companyID).Scan(&ok); err != nil {
						return err
					}
					if !ok {
						return ErrInvalidRef
					}
				} else if err := belongs(ctx, tx, l.table, companyID, *l.v); err != nil {
					return err
				}
			}
			set.add(l.col, nz(l.v))
		}
		if due != nil {
			set.add("due_at", *due)
			set.sets = append(set.sets, "reminded_at = NULL") // remind again at the new time
		}
		if f.DurationMin != nil {
			if *f.DurationMin <= 0 {
				set.add("duration_min", nil)
			} else {
				set.add("duration_min", *f.DurationMin)
			}
		}
		completed, reopened := false, false
		if f.Done != nil {
			if *f.Done && cur.DoneAt == nil {
				set.sets = append(set.sets, "done_at = now()")
				completed = true
			} else if !*f.Done && cur.DoneAt != nil {
				set.sets = append(set.sets, "done_at = NULL")
				reopened = true
			}
		}
		if len(set.sets) == 0 {
			out = cur
			return nil
		}
		set.sets = append(set.sets, "updated_at = now()")
		if _, err := tx.Exec(ctx, `UPDATE crm_tasks SET `+strings.Join(set.sets, ", ")+` WHERE id = `+set.arg(id), set.args...); err != nil {
			return err
		}
		if out, err = getTask(ctx, tx, companyID, id); err != nil {
			return err
		}
		switch {
		case completed:
			return emitTask(ctx, tx, companyID, a, out, "task.completed", nil)
		case reopened:
			return emitTask(ctx, tx, companyID, a, out, "task.reopened", nil)
		case due != nil && !due.Equal(cur.DueAt):
			return emitTask(ctx, tx, companyID, a, out, "task.rescheduled", map[string]any{"from": cur.DueAt})
		}
		return nil
	})
	return out, err
}

func (s *PgStore) SetTaskDeleted(ctx context.Context, companyID string, a Actor, id string, deleted bool) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE crm_tasks SET deleted_at = CASE WHEN $3 THEN now() END, updated_at = now()
			WHERE company_id = $1 AND id = $2 AND (deleted_at IS NULL) = $3`, companyID, id, deleted)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if !deleted {
			return nil
		}
		t, err := scanTask(tx.QueryRow(ctx, taskSelect+` WHERE t.id = $1`, id))
		if err != nil {
			return err
		}
		return emitTask(ctx, tx, companyID, a, t, "task.deleted", nil)
	})
}

/* ── Service ────────────────────────────────────────────────────────────── */

func (s *Service) Tasks(ctx context.Context, u auth.User, f TaskFilter) ([]Task, error) {
	pg, err := s.pgStore()
	if err != nil {
		return nil, err
	}
	if !seesAll(u) {
		f.OwnerID = u.ID
	}
	if f.DealID != "" {
		if _, err := s.deal(ctx, u, f.DealID); err != nil {
			return nil, err
		}
		if !seesAll(u) {
			f.OwnerID = "" // a seller's own deal: every task of it
		}
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 300
	}
	return pg.Tasks(ctx, u.CompanyID, f)
}

func (s *Service) TaskSummary(ctx context.Context, u auth.User, ownerID string) (TaskSummary, error) {
	pg, err := s.pgStore()
	if err != nil {
		return TaskSummary{}, err
	}
	if !seesAll(u) {
		ownerID = u.ID
	}
	return pg.TaskSummary(ctx, u.CompanyID, ownerID)
}

func parseDue(v string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, v, brt); err == nil {
			if layout == "2006-01-02" {
				t = t.Add(9 * time.Hour) // a date alone: 9h
			}
			if t.Year() < 2000 || t.Year() > 2100 {
				break
			}
			return t, nil
		}
	}
	return time.Time{}, &FieldError{"dueAt", "Escolha a data e a hora."}
}

func normalizeTask(f *TaskFields, creating bool) error {
	if f.Kind != nil || creating {
		k := "task"
		if f.Kind != nil && *f.Kind != "" {
			k = *f.Kind
		}
		if _, ok := taskKinds[k]; !ok {
			return &FieldError{"kind", "Escolha o tipo da tarefa."}
		}
		f.Kind = &k
	}
	if f.Title != nil || creating {
		t := ""
		if f.Title != nil {
			t = collapse(*f.Title)
		}
		if t == "" && f.Kind != nil {
			t = taskKinds[*f.Kind] // "Ligação" is a fine title
		}
		if t == "" {
			return &FieldError{"title", "Diga o que precisa ser feito."}
		}
		if utf8.RuneCountInString(t) > 200 {
			return &FieldError{"title", "Use até 200 caracteres."}
		}
		f.Title = &t
	}
	if err := text(&f.Notes, "notes", 5000); err != nil {
		return err
	}
	if f.Guests != nil {
		g, err := cleanGuests(*f.Guests)
		if err != nil {
			return err
		}
		f.Guests = &g
	}
	if f.DurationMin != nil && *f.DurationMin > 24*60 {
		return &FieldError{"durationMin", "A duração vai até 24 horas."}
	}
	for _, p := range []*string{f.DealID, f.ContactID, f.OrganizationID, f.OwnerID} {
		if err := ref(p); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) task(ctx context.Context, u auth.User, id string) (Task, error) {
	pg, err := s.pgStore()
	if err != nil {
		return Task{}, err
	}
	t, err := pg.Task(ctx, u.CompanyID, id)
	if err != nil {
		return t, err
	}
	if !seesAll(u) && (t.Owner == nil || t.Owner.ID != u.ID) {
		return Task{}, ErrNotFound
	}
	return t, nil
}

func (s *Service) CreateTask(ctx context.Context, u auth.User, f TaskFields) (Task, error) {
	pg, err := s.pgStore()
	if err != nil {
		return Task{}, err
	}
	if err := normalizeTask(&f, true); err != nil {
		return Task{}, err
	}
	if f.DueAt == nil || *f.DueAt == "" {
		return Task{}, &FieldError{"dueAt", "Escolha a data e a hora."}
	}
	due, err := parseDue(*f.DueAt)
	if err != nil {
		return Task{}, err
	}
	if f.OwnerID == nil || *f.OwnerID == "" || !seesAll(u) {
		f.OwnerID = &u.ID
	}
	if f.DealID != nil && *f.DealID != "" {
		if _, err := s.deal(ctx, u, *f.DealID); err != nil {
			return Task{}, ErrInvalidRef
		}
	}
	t, err := pg.CreateTask(ctx, u.CompanyID, actorOf(u), f, due)
	if err != nil || f.Calendar == nil || !*f.Calendar {
		return t, err
	}
	return s.syncTaskEvent(ctx, u, t, f), nil
}

func (s *Service) UpdateTask(ctx context.Context, u auth.User, id string, f TaskFields) (Task, error) {
	pg, err := s.pgStore()
	if err != nil {
		return Task{}, err
	}
	if _, err := s.task(ctx, u, id); err != nil {
		return Task{}, err
	}
	if err := normalizeTask(&f, false); err != nil {
		return Task{}, err
	}
	if f.OwnerID != nil && !seesAll(u) && *f.OwnerID != u.ID {
		return Task{}, &FieldError{"ownerId", "Só gestores passam a tarefa para outra pessoa."}
	}
	if f.OwnerID != nil && *f.OwnerID == "" {
		f.OwnerID = &u.ID
	}
	var due *time.Time
	if f.DueAt != nil {
		d, err := parseDue(*f.DueAt)
		if err != nil {
			return Task{}, err
		}
		due = &d
	}
	t, err := pg.UpdateTask(ctx, u.CompanyID, actorOf(u), id, f, due)
	if err != nil || !calendarTouched(f) || (t.eventID == "" && (f.Calendar == nil || !*f.Calendar)) {
		return t, err
	}
	return s.syncTaskEvent(ctx, u, t, f), nil
}

func (s *Service) SetTaskDeleted(ctx context.Context, u auth.User, id string, deleted bool) error {
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	if deleted {
		t, err := s.task(ctx, u, id)
		if err != nil {
			return err
		}
		if err := pg.SetTaskDeleted(ctx, u.CompanyID, actorOf(u), id, true); err != nil {
			return err
		}
		s.dropTaskEvent(ctx, u.CompanyID, t)
		return nil
	}
	if err := pg.SetTaskDeleted(ctx, u.CompanyID, actorOf(u), id, false); err != nil {
		return err
	}
	// Restored: its Google Agenda event comes back too.
	if t, err := pg.Task(ctx, u.CompanyID, id); err == nil && t.googleUser != "" && t.eventID == "" {
		on := true
		s.syncTaskEvent(ctx, u, t, TaskFields{Calendar: &on})
	}
	return nil
}
