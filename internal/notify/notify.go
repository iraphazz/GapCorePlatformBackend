// Package notify is the bell: what each person needs to know without opening
// the CRM — a new lead, a negotiation or task handed to them, a WhatsApp
// message from their client, a sale closed by the team — and a reminder shortly
// before each task. Reminders and new leads also go by e-mail (each person can
// turn that off).
//
// Notifications come from crm_events, read in order with a cursor
// (notifier_state), the same feed webhooks use.
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
)

// RemindBefore is how early a task reminder arrives.
const RemindBefore = 15 * time.Minute

type Notification struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	Title      string    `json:"title"`
	Body       string    `json:"body,omitempty"`
	EntityType string    `json:"entityType,omitempty"`
	EntityID   string    `json:"entityId,omitempty"`
	Link       string    `json:"link"` // app route, e.g. "crm/negociacao-<id>"
	Read       bool      `json:"read"`
	CreatedAt  time.Time `json:"createdAt"`
}

// Link is where a notification opens in the app.
func Link(entityType, entityID string) string {
	switch entityType {
	case "deal":
		return "crm/negociacao-" + entityID
	case "task":
		return "crm/tasks"
	case "contact":
		return "crm/contacts"
	case "organization":
		return "crm/organizations"
	case "conversation":
		return "crm/conversas-" + entityID
	}
	return "crm"
}

type Service struct {
	db     *pgxpool.Pool
	mail   mail.Sender
	appURL string
	log    *slog.Logger
	brt    *time.Location
}

func NewService(db *pgxpool.Pool, sender mail.Sender, appURL string, log *slog.Logger) *Service {
	brt, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		brt = time.FixedZone("BRT", -3*60*60)
	}
	return &Service{db: db, mail: sender, appURL: strings.TrimRight(appURL, "/"), log: log, brt: brt}
}

/* ── Reading ──────────────────────────────────────────────────────────── */

func (s *Service) List(ctx context.Context, userID string, limit int) ([]Notification, int, bool, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text, kind, title, coalesce(body, ''), coalesce(entity_type, ''),
		coalesce(entity_id::text, ''), read_at IS NOT NULL, created_at
		FROM notifications WHERE user_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, 0, false, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Notification, error) {
		var n Notification
		err := r.Scan(&n.ID, &n.Kind, &n.Title, &n.Body, &n.EntityType, &n.EntityID, &n.Read, &n.CreatedAt)
		n.Link = Link(n.EntityType, n.EntityID)
		return n, err
	})
	if err != nil {
		return nil, 0, false, err
	}
	if items == nil {
		items = []Notification{}
	}
	var unread int
	var email bool
	err = s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM notifications WHERE user_id = $1 AND read_at IS NULL),
		(SELECT notify_email FROM users WHERE id = $1)`, userID).Scan(&unread, &email)
	return items, unread, email, err
}

// MarkRead marks the given notifications (or all of them) as read.
func (s *Service) MarkRead(ctx context.Context, userID string, ids []string, all bool) error {
	if all {
		_, err := s.db.Exec(ctx, `UPDATE notifications SET read_at = now() WHERE user_id = $1 AND read_at IS NULL`, userID)
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE notifications SET read_at = now()
		WHERE user_id = $1 AND read_at IS NULL AND id::text = ANY ($2)`, userID, ids)
	return err
}

func (s *Service) SetEmail(ctx context.Context, userID string, on bool) error {
	_, err := s.db.Exec(ctx, `UPDATE users SET notify_email = $2, updated_at = now() WHERE id = $1`, userID, on)
	return err
}

/* ── Producing ────────────────────────────────────────────────────────── */

// Run turns CRM events into notifications and sends task reminders until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for i := 0; ; i++ {
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("notifier failed", "err", err)
		}
		if i%180 == 0 { // about once an hour
			if _, err := s.db.Exec(ctx, `DELETE FROM notifications WHERE created_at < now() - interval '90 days'`); err != nil && ctx.Err() == nil {
				s.log.Error("notification cleanup failed", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick is one pass: pending events first, then due reminders and clients
// waiting too long for an answer.
func (s *Service) Tick(ctx context.Context) error {
	for {
		n, err := s.processEvents(ctx)
		if err != nil {
			return err
		}
		if n < eventBatch {
			break
		}
	}
	if err := s.remind(ctx); err != nil {
		return err
	}
	return s.slowReplies(ctx)
}

// slowReplies warns, once per wait, about open conversations whose client has
// waited longer than the company's limit: the responsável, or the managers
// when nobody has the conversation.
func (s *Service) slowReplies(ctx context.Context) error {
	var out []outgoing
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE crm_conversations c SET waiting_alerted_at = now()
			FROM crm_contacts ct
			WHERE ct.id = c.contact_id AND ct.deleted_at IS NULL
			AND c.status = 'open' AND c.waiting_since IS NOT NULL AND c.waiting_alerted_at IS NULL
			AND coalesce((SELECT reply_alert_minutes FROM crm_settings st WHERE st.company_id = c.company_id), 30) > 0
			AND c.waiting_since < now() - make_interval(mins => coalesce((SELECT reply_alert_minutes FROM crm_settings st WHERE st.company_id = c.company_id), 30))
			RETURNING c.company_id::text, c.contact_id::text, coalesce(c.assigned_to::text, ''), ct.name, c.waiting_since, c.last_preview`)
		if err != nil {
			return err
		}
		type wait struct {
			company, contact, assignee, name, preview string
			since                                     time.Time
		}
		ws, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wait, error) {
			var w wait
			return w, r.Scan(&w.company, &w.contact, &w.assignee, &w.name, &w.since, &w.preview)
		})
		if err != nil {
			return err
		}
		for _, w := range ws {
			n := Notification{Kind: "waiting", Title: w.name + " está sem resposta há " + Waited(time.Since(w.since)),
				Body: w.preview, EntityType: "conversation", EntityID: w.contact}
			recipients := []string{w.assignee}
			if w.assignee == "" {
				if recipients, err = managers(ctx, tx, w.company); err != nil {
					return err
				}
			}
			for _, uid := range recipients {
				o, err := insert(ctx, tx, w.company, uid, n, false)
				if err != nil {
					return err
				}
				out = append(out, o)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.deliver(ctx, out)
	return nil
}

// Waited is how long someone has waited: "35 min", "2 h", "3 dias".
func Waited(d time.Duration) string {
	switch m := int(d.Minutes()); {
	case m < 1:
		return "menos de 1 min"
	case m < 60:
		return fmt.Sprintf("%d min", m)
	case m < 24*60:
		return fmt.Sprintf("%d h", m/60)
	case m < 48*60:
		return "1 dia"
	default:
		return fmt.Sprintf("%d dias", m/(24*60))
	}
}

// outgoing is a notification created in a transaction, e-mailed after commit.
type outgoing struct {
	userID string
	n      Notification
	email  bool
}

type event struct {
	id                   int64
	companyID            string
	entityType, entityID string
	typ                  string
	actorID, actorKind   string
	actorName            string
	data                 map[string]any
}

const eventBatch = 200

func (s *Service) processEvents(ctx context.Context) (int, error) {
	var out []outgoing
	var count int
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var cursor int64
		// FOR UPDATE: two API instances never process the same events.
		if err := tx.QueryRow(ctx, `SELECT last_event_id FROM notifier_state FOR UPDATE`).Scan(&cursor); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT e.id, e.company_id::text, e.entity_type, e.entity_id::text, e.type,
			coalesce(e.actor_id::text, ''), e.actor_kind, coalesce(e.actor_name, u.name, ''), e.data
			FROM crm_events e LEFT JOIN users u ON u.id = e.actor_id
			WHERE e.id > $1 ORDER BY e.id LIMIT $2`, cursor, eventBatch)
		if err != nil {
			return err
		}
		evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (event, error) {
			var e event
			var raw []byte
			err := r.Scan(&e.id, &e.companyID, &e.entityType, &e.entityID, &e.typ, &e.actorID, &e.actorKind, &e.actorName, &raw)
			if err == nil {
				_ = json.Unmarshal(raw, &e.data)
			}
			return e, err
		})
		if err != nil {
			return err
		}
		count = len(evs)
		if count == 0 {
			return nil
		}
		for _, e := range evs {
			got, err := s.fromEvent(ctx, tx, e)
			if err != nil {
				return fmt.Errorf("event %d: %w", e.id, err)
			}
			out = append(out, got...)
			if e.typ == "deal.won" && e.entityType == "deal" {
				got, err := s.goalAlerts(ctx, tx, e)
				if err != nil {
					return fmt.Errorf("event %d goals: %w", e.id, err)
				}
				out = append(out, got...)
			}
		}
		_, err = tx.Exec(ctx, `UPDATE notifier_state SET last_event_id = $1`, evs[len(evs)-1].id)
		return err
	})
	if err != nil {
		return 0, err
	}
	s.deliver(ctx, out)
	return count, nil
}

func str(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

// fromEvent decides who hears about an event, and inserts their notifications.
func (s *Service) fromEvent(ctx context.Context, tx pgx.Tx, e event) ([]outgoing, error) {
	target := str(e.data, "target")
	by := e.actorName
	var recipients []string
	var n Notification
	email := false

	switch e.typ {
	case "deal.created":
		owner, err := scalar(ctx, tx, `SELECT coalesce(owner_id::text, '') FROM crm_deals WHERE id = $1`, e.entityID)
		if err != nil {
			return nil, err
		}
		if e.actorKind != "user" {
			// A lead that arrived by itself (site, form, Facebook, WhatsApp…):
			// named after the person or company, since deal titles from
			// integrations are often generic ("Conversa no WhatsApp").
			who, err := client(ctx, tx, e.entityID)
			if err != nil {
				return nil, err
			}
			if who == "" {
				who = target
			}
			n = Notification{Kind: "lead", Title: "Novo lead: " + who}
			var body []string
			if target != "" && target != who {
				body = append(body, target)
			}
			// actor_name is the integration's name ("Formulário do site").
			if by != "" {
				body = append(body, "chegou por "+by)
			}
			n.Body = upperFirst(strings.Join(body, " · "))
			email = true
			if owner != "" {
				recipients = []string{owner}
			} else if recipients, err = managers(ctx, tx, e.companyID); err != nil {
				return nil, err
			}
		} else if owner != "" && owner != e.actorID {
			n = Notification{Kind: "assigned", Title: "Negociação nova para você: " + target, Body: "Criada por " + by}
			recipients = []string{owner}
		}
		n.EntityType, n.EntityID = "deal", e.entityID

	case "deal.updated":
		if !hasField(e.data, "owner") {
			return nil, nil
		}
		owner, err := scalar(ctx, tx, `SELECT coalesce(owner_id::text, '') FROM crm_deals WHERE id = $1`, e.entityID)
		if err != nil {
			return nil, err
		}
		if owner != "" && owner != e.actorID {
			n = Notification{Kind: "assigned", Title: "Negociação passou para você: " + target, EntityType: "deal", EntityID: e.entityID}
			if by != "" {
				n.Body = "Por " + by
			}
			recipients = []string{owner}
		}

	case "task.created":
		taskID := str(e.data, "taskId")
		if taskID == "" || (e.entityType != "deal" && e.entityType != "task" && e.entityType != "contact" && e.entityType != "organization") {
			return nil, nil
		}
		if e.entityType == "contact" && dealTask(ctx, tx, taskID) {
			return nil, nil // the deal's event already covers it
		}
		var owner string
		var due time.Time
		var dealID *string
		err := tx.QueryRow(ctx, `SELECT coalesce(owner_id::text, ''), due_at, deal_id::text FROM crm_tasks WHERE id = $1`, taskID).
			Scan(&owner, &due, &dealID)
		if err == pgx.ErrNoRows {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		if owner == "" || owner == e.actorID {
			return nil, nil
		}
		n = Notification{Kind: "task", Title: "Nova tarefa para você: " + target, Body: s.when(due)}
		if by != "" {
			n.Body = by + " · " + n.Body
		}
		n.EntityType, n.EntityID = "task", taskID
		if dealID != nil {
			n.EntityType, n.EntityID = "deal", *dealID
		}
		recipients = []string{owner}

	case "message.received":
		if e.entityType != "contact" {
			return nil, nil
		}
		var owner, dealID, dealOwner string
		err := tx.QueryRow(ctx, `SELECT coalesce(c.owner_id::text, ''), coalesce(d.id::text, ''), coalesce(d.owner_id::text, '')
			FROM crm_contacts c
			LEFT JOIN LATERAL (SELECT id, owner_id FROM crm_deals WHERE contact_id = c.id AND status = 'open' AND deleted_at IS NULL
				ORDER BY updated_at DESC LIMIT 1) d ON true
			WHERE c.id = $1`, e.entityID).Scan(&owner, &dealID, &dealOwner)
		if err == pgx.ErrNoRows {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		// The inbox has the conversation: the bell opens it there.
		n = Notification{Kind: "message", Title: "Mensagem de " + target, Body: str(e.data, "preview"), EntityType: "contact", EntityID: e.entityID}
		assignee, inInbox, err := conversationOwner(ctx, tx, e.entityID)
		if err != nil {
			return nil, err
		}
		if inInbox {
			n.EntityType = "conversation"
		} else if dealID != "" {
			n.EntityType, n.EntityID = "deal", dealID
		}
		switch {
		case assignee != "":
			recipients = []string{assignee}
		case inInbox:
			if recipients, err = managers(ctx, tx, e.companyID); err != nil {
				return nil, err
			}
		case dealOwner != "":
			recipients = []string{dealOwner}
		case owner != "":
			recipients = []string{owner}
		default:
			if recipients, err = managers(ctx, tx, e.companyID); err != nil {
				return nil, err
			}
		}
		// One unread notice per conversation is enough.
		var kept []string
		for _, r := range recipients {
			var dup bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM notifications WHERE user_id = $1 AND kind = 'message'
				AND entity_id = $2 AND read_at IS NULL AND created_at > now() - interval '2 hours')`, r, n.EntityID).Scan(&dup); err != nil {
				return nil, err
			}
			if !dup {
				kept = append(kept, r)
			}
		}
		recipients = kept

	case "proposal.viewed", "proposal.accepted", "proposal.declined":
		if e.entityType != "deal" {
			return nil, nil
		}
		num := ""
		if v, ok := e.data["number"].(float64); ok {
			num = fmt.Sprintf(" nº %d", int(v))
		}
		who, err := client(ctx, tx, e.entityID)
		if err != nil {
			return nil, err
		}
		who = firstOf(who, target)
		switch e.typ {
		case "proposal.viewed":
			n = Notification{Kind: "proposal", Title: who + " abriu a proposta" + num, Body: target}
		case "proposal.accepted":
			n = Notification{Kind: "proposal", Title: "Proposta" + num + " aceita por " + firstOf(str(e.data, "name"), who), Body: target}
			if v, ok := e.data["totalCents"].(float64); ok && v > 0 {
				n.Body += " · " + brl(int64(v))
			}
			email = true
		default:
			n = Notification{Kind: "proposal", Title: who + " recusou a proposta" + num, Body: firstOf(str(e.data, "reason"), target)}
		}
		n.EntityType, n.EntityID = "deal", e.entityID
		owner, err := scalar(ctx, tx, `SELECT coalesce(owner_id::text, '') FROM crm_deals WHERE id = $1`, e.entityID)
		if err != nil {
			return nil, err
		}
		if owner != "" {
			recipients = []string{owner}
		} else if recipients, err = managers(ctx, tx, e.companyID); err != nil {
			return nil, err
		}

	case "conversation.assigned":
		to := str(e.data, "toId")
		if e.entityType != "contact" || to == "" || to == e.actorID {
			return nil, nil
		}
		n = Notification{Kind: "assigned", Title: "Conversa passou para você: " + target, EntityType: "conversation", EntityID: e.entityID}
		if by != "" {
			n.Body = "Por " + by
		}
		recipients = []string{to}

	case "deal.won":
		n = Notification{Kind: "won", Title: "Venda fechada: " + target, EntityType: "deal", EntityID: e.entityID}
		var body []string
		if who, err := client(ctx, tx, e.entityID); err != nil {
			return nil, err
		} else if who != "" && !strings.Contains(target, who) {
			body = append(body, who)
		}
		if v, ok := e.data["valueCents"].(float64); ok && v > 0 {
			body = append(body, brl(int64(v)))
		}
		if by != "" {
			body = append(body, "por "+by)
		}
		n.Body = strings.Join(body, " · ")
		ms, err := managers(ctx, tx, e.companyID)
		if err != nil {
			return nil, err
		}
		owner, err := scalar(ctx, tx, `SELECT coalesce(owner_id::text, '') FROM crm_deals WHERE id = $1`, e.entityID)
		if err != nil {
			return nil, err
		}
		for _, m := range append(ms, owner) {
			if m != "" && m != e.actorID && !contains(recipients, m) {
				recipients = append(recipients, m)
			}
		}

	default:
		return nil, nil
	}

	var out []outgoing
	for _, uid := range recipients {
		if uid == "" {
			continue
		}
		o, err := insert(ctx, tx, e.companyID, uid, n, email)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// goalAlerts tells a person (or the managers, for the team) when a sale
// carries this month's goal past 50% and past 100%, once each.
func (s *Service) goalAlerts(ctx context.Context, tx pgx.Tx, e event) ([]outgoing, error) {
	var owner string
	var closed time.Time
	err := tx.QueryRow(ctx, `SELECT coalesce(owner_id::text, ''), closed_at FROM crm_deals WHERE id = $1 AND status = 'won'`, e.entityID).Scan(&owner, &closed)
	if err == pgx.ErrNoRows {
		return nil, nil // reopened meanwhile
	} else if err != nil {
		return nil, err
	}
	c := closed.In(s.brt)
	start := time.Date(c.Year(), c.Month(), 1, 0, 0, 0, 0, s.brt)
	end := start.AddDate(0, 1, 0)
	rows, err := tx.Query(ctx, `SELECT id::text, coalesce(user_id::text, ''), metric, target, alerted_half IS NOT NULL, alerted_full IS NOT NULL
		FROM crm_goals WHERE company_id = $1 AND month = $2::date AND (user_id IS NULL OR user_id::text = $3) FOR UPDATE`,
		e.companyID, start.Format(time.DateOnly), owner)
	if err != nil {
		return nil, err
	}
	type goal struct {
		id, user, metric string
		target           int64
		half, full       bool
	}
	goals, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (goal, error) {
		var g goal
		return g, r.Scan(&g.id, &g.user, &g.metric, &g.target, &g.half, &g.full)
	})
	if err != nil {
		return nil, err
	}
	var out []outgoing
	months := []string{"janeiro", "fevereiro", "março", "abril", "maio", "junho", "julho", "agosto", "setembro", "outubro", "novembro", "dezembro"}
	for _, g := range goals {
		var count, value int64
		if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(value_cents), 0) FROM crm_deals
			WHERE company_id = $1 AND status = 'won' AND deleted_at IS NULL AND closed_at >= $2 AND closed_at < $3
			AND ($4 = '' OR owner_id::text = $4)`, e.companyID, start, end, g.user).Scan(&count, &value); err != nil {
			return nil, err
		}
		done := count
		if g.metric == "revenue" {
			done = value
		}
		var level string
		switch {
		case done >= g.target && !g.full:
			level = "full"
		case done*2 >= g.target && !g.half:
			level = "half"
		default:
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE crm_goals SET alerted_half = coalesce(alerted_half, now()),
			alerted_full = CASE WHEN $2 THEN now() ELSE alerted_full END WHERE id = $1`, g.id, level == "full"); err != nil {
			return nil, err
		}
		what := "da meta de vendas"
		progress := fmt.Sprintf("%d de %d vendas em %s", count, g.target, months[start.Month()-1])
		if g.metric == "revenue" {
			what = "da meta de receita"
			progress = fmt.Sprintf("%s de %s em %s", brl(value), brl(g.target), months[start.Month()-1])
		}
		n := Notification{Kind: "goal", Body: progress, EntityType: "deal", EntityID: e.entityID}
		var recipients []string
		if g.user == "" {
			n.Title = "A equipe passou de 50% " + what
			if level == "full" {
				n.Title = "Meta da equipe batida! 100% " + what
			}
			if recipients, err = managers(ctx, tx, e.companyID); err != nil {
				return nil, err
			}
		} else {
			n.Title = "Você passou de 50% " + what
			if level == "full" {
				n.Title = "Meta batida! Você chegou a 100% " + what + " 🎉"
			}
			recipients = []string{g.user}
		}
		for _, uid := range recipients {
			o, err := insert(ctx, tx, e.companyID, uid, n, false)
			if err != nil {
				return nil, err
			}
			out = append(out, o)
		}
	}
	return out, nil
}

// remind creates the reminders of tasks due within RemindBefore.
func (s *Service) remind(ctx context.Context) error {
	var out []outgoing
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// Tasks long overdue that were never reminded: too late to be useful.
		if _, err := tx.Exec(ctx, `UPDATE crm_tasks SET reminded_at = now()
			WHERE reminded_at IS NULL AND done_at IS NULL AND deleted_at IS NULL AND owner_id IS NOT NULL
			AND due_at <= now() - interval '1 hour'`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE crm_tasks t SET reminded_at = now()
			WHERE t.reminded_at IS NULL AND t.done_at IS NULL AND t.deleted_at IS NULL AND t.owner_id IS NOT NULL
			AND t.due_at <= now() + $1::interval
			RETURNING t.id::text, t.company_id::text, t.owner_id::text, t.title, t.due_at, coalesce(t.deal_id::text, ''),
				coalesce((SELECT name FROM crm_contacts WHERE id = t.contact_id), (SELECT name FROM crm_organizations WHERE id = t.organization_id), '')`,
			fmt.Sprintf("%d seconds", int(RemindBefore.Seconds())))
		if err != nil {
			return err
		}
		type due struct {
			id, company, owner, title, deal, who string
			at                                   time.Time
		}
		ds, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
			var d due
			return d, r.Scan(&d.id, &d.company, &d.owner, &d.title, &d.at, &d.deal, &d.who)
		})
		if err != nil {
			return err
		}
		for _, d := range ds {
			n := Notification{Kind: "reminder", Title: s.when(d.at) + ": " + d.title, Body: d.who, EntityType: "task", EntityID: d.id}
			if d.deal != "" {
				n.EntityType, n.EntityID = "deal", d.deal
			}
			o, err := insert(ctx, tx, d.company, d.owner, n, true)
			if err != nil {
				return err
			}
			out = append(out, o)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.deliver(ctx, out)
	return nil
}

func insert(ctx context.Context, tx pgx.Tx, companyID, userID string, n Notification, email bool) (outgoing, error) {
	n.Title = cut(n.Title, 200)
	n.Body = cut(n.Body, 300)
	var et, eid *string
	if n.EntityType != "" && n.EntityID != "" {
		et, eid = &n.EntityType, &n.EntityID
	}
	// clock_timestamp(): several notifications made in one pass still get
	// distinct times, so the list keeps a stable order.
	err := tx.QueryRow(ctx, `INSERT INTO notifications (company_id, user_id, kind, title, body, entity_type, entity_id, created_at)
		SELECT $1, u.id, $3, $4, nullif($5, ''), $6, $7::uuid, clock_timestamp() FROM users u
		WHERE u.id = $2 AND u.company_id = $1 AND u.status = 'active'
		RETURNING id::text, created_at`, companyID, userID, n.Kind, n.Title, n.Body, et, eid).Scan(&n.ID, &n.CreatedAt)
	if err == pgx.ErrNoRows {
		return outgoing{}, nil // disabled or gone
	}
	n.Link = Link(n.EntityType, n.EntityID)
	return outgoing{userID: userID, n: n, email: email}, err
}

// deliver e-mails the notifications that ask for it, to people who want e-mail.
func (s *Service) deliver(ctx context.Context, out []outgoing) {
	if s.mail == nil {
		return
	}
	for _, o := range out {
		if !o.email || o.n.ID == "" {
			continue
		}
		var to, name string
		var on bool
		if err := s.db.QueryRow(ctx, `SELECT email::text, name, notify_email FROM users WHERE id = $1`, o.userID).Scan(&to, &name, &on); err != nil || !on {
			continue
		}
		body := fmt.Sprintf("Olá, %s!\n\n%s\n", first(name), o.n.Title)
		if o.n.Body != "" {
			body += o.n.Body + "\n"
		}
		body += fmt.Sprintf("\nAbrir no GapCore: %s/#/%s\n\nPara não receber estes e-mails, desligue em Notificações (o sino, no topo da tela).\n", s.appURL, o.n.Link)
		if err := s.mail.Send(ctx, mail.Message{To: to, Subject: o.n.Title, Text: body}); err != nil {
			s.log.Error("notification e-mail failed", "err", err)
		}
	}
}

/* ── Helpers ──────────────────────────────────────────────────────────── */

// when is "Hoje às 14:30", "Amanhã às 9:00" or "12/11 às 10:00" (Brasília).
func (s *Service) when(t time.Time) string {
	t = t.In(s.brt)
	now := time.Now().In(s.brt)
	day := func(x time.Time) time.Time { y, m, d := x.Date(); return time.Date(y, m, d, 0, 0, 0, 0, s.brt) }
	hm := t.Format("15:04")
	switch day(t).Sub(day(now)) {
	case 0:
		return "Hoje às " + hm
	case 24 * time.Hour:
		return "Amanhã às " + hm
	case -24 * time.Hour:
		return "Ontem às " + hm
	}
	return t.Format("02/01") + " às " + hm
}

func scalar(ctx context.Context, tx pgx.Tx, sql string, args ...any) (string, error) {
	var v string
	err := tx.QueryRow(ctx, sql, args...).Scan(&v)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return v, err
}

// client is the deal's contact (or company) name, "" when it has neither.
func client(ctx context.Context, tx pgx.Tx, dealID string) (string, error) {
	return scalar(ctx, tx, `SELECT coalesce(c.name, o.name, '') FROM crm_deals d
		LEFT JOIN crm_contacts c ON c.id = d.contact_id LEFT JOIN crm_organizations o ON o.id = d.organization_id
		WHERE d.id = $1`, dealID)
}

func managers(ctx context.Context, tx pgx.Tx, companyID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id::text FROM users WHERE company_id = $1 AND status = 'active' AND role IN ('admin', 'manager')`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// conversationOwner: who has the contact's inbox conversation, and whether
// there is one at all.
func conversationOwner(ctx context.Context, tx pgx.Tx, contactID string) (string, bool, error) {
	var owner string
	err := tx.QueryRow(ctx, `SELECT coalesce(assigned_to::text, '') FROM crm_conversations WHERE contact_id = $1`, contactID).Scan(&owner)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	return owner, err == nil, err
}

func dealTask(ctx context.Context, tx pgx.Tx, taskID string) bool {
	var ok bool
	_ = tx.QueryRow(ctx, `SELECT deal_id IS NOT NULL FROM crm_tasks WHERE id = $1`, taskID).Scan(&ok)
	return ok
}

func hasField(data map[string]any, f string) bool {
	fs, _ := data["fields"].([]any)
	for _, x := range fs {
		if x == f {
			return true
		}
	}
	return false
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func upperFirst(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return s
	}
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

func firstOf(v ...string) string {
	for _, x := range v {
		if x != "" {
			return x
		}
	}
	return ""
}

func first(name string) string {
	f, _, _ := strings.Cut(strings.TrimSpace(name), " ")
	return f
}

// brl formats cents as "R$ 12.345,00".
func brl(cents int64) string {
	reais := fmt.Sprint(cents / 100)
	var b strings.Builder
	for i, r := range reais {
		if i > 0 && (len(reais)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(r)
	}
	return fmt.Sprintf("R$ %s,%02d", b.String(), cents%100)
}
