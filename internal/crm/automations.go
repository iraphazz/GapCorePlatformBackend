package crm

// Automações simples: "Quando… então…". A rule has one trigger (a deal
// entered a stage, was created, sat still for N days, was won or lost) and one
// action (create a task, send a WhatsApp message, hand the deal to someone,
// ring the bell).
//
// The engine reads crm_events with its own cursor (automation_state), like the
// bell, and sweeps for stale deals. Each rule runs once per deal and trigger
// (crm_automation_runs); what it does is recorded as actor_kind 'system' with
// the rule's name, and its own events never trigger it again.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

// Trigger is when a rule runs.
type Trigger struct {
	// stage_entered | deal_created | deal_stale | deal_won | deal_lost
	Type string `json:"type"`
	// stage_entered: the stage; deal_stale: only deals in this stage ("" = any).
	StageID string `json:"stageId,omitempty"`
	// deal_created: any | integration (a lead that arrived by itself) | person
	By string `json:"by,omitempty"`
	// deal_stale: days without changing stage.
	Days int `json:"days,omitempty"`
	// Template: which ready-made rule this came from (the screen marks it as on).
	Template string `json:"template,omitempty"`
}

// Action is what a rule does.
type Action struct {
	// create_task | send_whatsapp | assign | notify
	Type string `json:"type"`
	// create_task
	Kind         string `json:"kind,omitempty"`
	Title        string `json:"title,omitempty"`
	DueInMinutes int    `json:"dueInMinutes,omitempty"`
	// create_task: "deal_owner" or a user id.
	Owner string `json:"owner,omitempty"`
	// send_whatsapp and notify, with {{nome}} and {{negociacao}}.
	Text string `json:"text,omitempty"`
	// assign: fixed (UserID) | round_robin (UserIDs; none = every active seller)
	Mode    string   `json:"mode,omitempty"`
	UserID  string   `json:"userId,omitempty"`
	UserIDs []string `json:"userIds,omitempty"`
	// notify: "deal_owner" | "managers" | a user id.
	To string `json:"to,omitempty"`
}

type Automation struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Trigger   Trigger   `json:"trigger"`
	Action    Action    `json:"action"`
	Active    bool      `json:"active"`
	CreatedAt time.Time `json:"createdAt"`
	// What it has done so far.
	Runs      int        `json:"runs"`
	Failures  int        `json:"failures"`
	LastRunAt *time.Time `json:"lastRunAt"`
	LastError string     `json:"lastError,omitempty"`
}

// AutomationFields: nil = keep.
type AutomationFields struct {
	Name    *string  `json:"name"`
	Trigger *Trigger `json:"trigger"`
	Action  *Action  `json:"action"`
	Active  *bool    `json:"active"`
}

// AutomationRun is one line of a rule's log.
type AutomationRun struct {
	ID        int64      `json:"id"`
	Deal      *Ref       `json:"deal"`
	Status    string     `json:"status"`
	Error     string     `json:"error,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	Finished  *time.Time `json:"finishedAt"`
}

const (
	maxAutomations = 50
	// WhatsApp sent by automations: per company, at most this many a minute.
	autoWhatsAppPerMinute = 10
	// A WhatsApp send held back by the limit waits for the next pass, up to this many passes.
	autoMaxAttempts = 30
)

var (
	triggerTypes = map[string]bool{"stage_entered": true, "deal_created": true, "deal_stale": true, "deal_won": true, "deal_lost": true}
	actionTypes  = map[string]bool{"create_task": true, "send_whatsapp": true, "assign": true, "notify": true}
	varRe        = regexp.MustCompile(`\{\{\s*(nome|negociacao|negociação)\s*\}\}`)
)

/* ── Validation ─────────────────────────────────────────────────────────── */

func (s *Service) cleanTrigger(ctx context.Context, companyID string, t *Trigger) error {
	t.Type = strings.TrimSpace(t.Type)
	if !triggerTypes[t.Type] {
		return &FieldError{"trigger", "Escolha quando a automação deve rodar."}
	}
	clean := Trigger{Type: t.Type, Template: cut(strings.TrimSpace(t.Template), 40)}
	switch t.Type {
	case "stage_entered":
		if t.StageID == "" {
			return &FieldError{"trigger.stageId", "Escolha a etapa."}
		}
		clean.StageID = t.StageID
	case "deal_created":
		clean.By = t.By
		if clean.By == "" {
			clean.By = "any"
		}
		if clean.By != "any" && clean.By != "integration" && clean.By != "person" {
			return &FieldError{"trigger.by", "Escolha quem criou a negociação."}
		}
	case "deal_stale":
		if t.Days < 1 || t.Days > 365 {
			return &FieldError{"trigger.days", "Use de 1 a 365 dias."}
		}
		clean.Days, clean.StageID = t.Days, t.StageID
	}
	if clean.StageID != "" {
		if !IsID(clean.StageID) {
			return ErrInvalidRef
		}
		var ok bool
		if err := s.pg.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_stages WHERE id = $1 AND company_id = $2)`, clean.StageID, companyID).Scan(&ok); err != nil {
			return err
		} else if !ok {
			return ErrInvalidRef
		}
	}
	*t = clean
	return nil
}

func (s *Service) cleanAction(ctx context.Context, companyID string, a *Action) error {
	a.Type = strings.TrimSpace(a.Type)
	if !actionTypes[a.Type] {
		return &FieldError{"action", "Escolha o que a automação deve fazer."}
	}
	user := func(id, field string) error {
		if !IsID(id) {
			return &FieldError{field, "Escolha uma pessoa da equipe."}
		}
		if err := belongs(ctx, s.pg.db, "users", companyID, id); err != nil {
			return &FieldError{field, "Essa pessoa não está mais na equipe."}
		}
		return nil
	}
	text := func(v string, max int, field, empty string) (string, error) {
		v = strings.TrimSpace(v)
		if v == "" {
			return "", &FieldError{field, empty}
		}
		if utf8.RuneCountInString(v) > max {
			return "", &FieldError{field, fmt.Sprintf("Use até %d caracteres.", max)}
		}
		return v, nil
	}
	clean := Action{Type: a.Type}
	var err error
	switch a.Type {
	case "create_task":
		if _, ok := taskKinds[a.Kind]; !ok {
			return &FieldError{"action.kind", "Escolha o tipo da tarefa."}
		}
		clean.Kind = a.Kind
		if clean.Title, err = text(collapse(a.Title), 200, "action.title", "Dê um título para a tarefa."); err != nil {
			return err
		}
		if a.DueInMinutes < 0 || a.DueInMinutes > 90*24*60 {
			return &FieldError{"action.dueInMinutes", "O prazo vai de agora até 90 dias depois."}
		}
		clean.DueInMinutes = a.DueInMinutes
		clean.Owner = a.Owner
		if clean.Owner == "" {
			clean.Owner = "deal_owner"
		}
		if clean.Owner != "deal_owner" {
			if err := user(clean.Owner, "action.owner"); err != nil {
				return err
			}
		}
	case "send_whatsapp":
		if clean.Text, err = text(a.Text, 1000, "action.text", "Escreva a mensagem."); err != nil {
			return err
		}
	case "notify":
		if clean.Text, err = text(collapse(a.Text), 200, "action.text", "Escreva o aviso."); err != nil {
			return err
		}
		clean.To = a.To
		if clean.To == "" {
			clean.To = "deal_owner"
		}
		if clean.To != "deal_owner" && clean.To != "managers" {
			if err := user(clean.To, "action.to"); err != nil {
				return err
			}
		}
	case "assign":
		clean.Mode = a.Mode
		switch a.Mode {
		case "fixed":
			if err := user(a.UserID, "action.userId"); err != nil {
				return err
			}
			clean.UserID = a.UserID
		case "round_robin":
			if len(a.UserIDs) > 50 {
				return &FieldError{"action.userIds", "Escolha até 50 pessoas."}
			}
			seen := map[string]bool{}
			for _, id := range a.UserIDs {
				if seen[id] {
					continue
				}
				if err := user(id, "action.userIds"); err != nil {
					return err
				}
				seen[id] = true
				clean.UserIDs = append(clean.UserIDs, id)
			}
		default:
			return &FieldError{"action.mode", "Escolha para quem a negociação vai."}
		}
	}
	*a = clean
	return nil
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

/* ── Store ──────────────────────────────────────────────────────────────── */

const automationSelect = `
	SELECT a.id::text, a.name, a.trigger, a.action, a.active, a.created_at,
	       (SELECT count(*) FROM crm_automation_runs r WHERE r.automation_id = a.id AND r.status = 'ok'),
	       (SELECT count(*) FROM crm_automation_runs r WHERE r.automation_id = a.id AND r.status = 'failed'),
	       (SELECT max(coalesce(r.finished_at, r.created_at)) FROM crm_automation_runs r WHERE r.automation_id = a.id AND r.status IN ('ok', 'failed')),
	       coalesce((SELECT r.error FROM crm_automation_runs r WHERE r.automation_id = a.id AND r.status = 'failed'
	                 AND r.created_at > now() - interval '7 days' ORDER BY r.id DESC LIMIT 1), '')
	FROM crm_automations a`

func scanAutomation(r pgx.Row) (Automation, error) {
	var a Automation
	err := r.Scan(&a.ID, &a.Name, &a.Trigger, &a.Action, &a.Active, &a.CreatedAt, &a.Runs, &a.Failures, &a.LastRunAt, &a.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *PgStore) Automations(ctx context.Context, companyID string) ([]Automation, error) {
	rows, err := s.db.Query(ctx, automationSelect+` WHERE a.company_id = $1 ORDER BY a.created_at`, companyID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Automation, error) { return scanAutomation(r) })
	if out == nil {
		out = []Automation{}
	}
	return out, err
}

func (s *PgStore) Automation(ctx context.Context, companyID, id string) (Automation, error) {
	return scanAutomation(s.db.QueryRow(ctx, automationSelect+` WHERE a.company_id = $1 AND a.id = $2`, companyID, id))
}

func (s *PgStore) CreateAutomation(ctx context.Context, companyID, userID string, a Automation) (Automation, error) {
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM crm_automations WHERE company_id = $1`, companyID).Scan(&n); err != nil {
		return Automation{}, err
	}
	if n >= maxAutomations {
		return Automation{}, &FieldError{"name", fmt.Sprintf("Cada empresa pode ter até %d automações.", maxAutomations)}
	}
	var id string
	err := s.db.QueryRow(ctx, `INSERT INTO crm_automations (company_id, name, trigger, action, active, created_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`, companyID, a.Name, a.Trigger, a.Action, a.Active, nz(&userID)).Scan(&id)
	if err != nil {
		return Automation{}, err
	}
	return s.Automation(ctx, companyID, id)
}

func (s *PgStore) UpdateAutomation(ctx context.Context, companyID, id string, f AutomationFields) (Automation, error) {
	var set setList
	if f.Name != nil {
		set.add("name", *f.Name)
	}
	if f.Trigger != nil {
		set.add("trigger", *f.Trigger)
		// A new "when" counts from now on (stale deals included).
		set.sets = append(set.sets, "activated_at = now()")
	}
	if f.Action != nil {
		set.add("action", *f.Action)
	}
	if f.Active != nil {
		set.add("active", *f.Active)
		// Turned on (again): only what happens from now on counts.
		set.sets = append(set.sets, "activated_at = CASE WHEN "+set.arg(*f.Active)+" AND NOT active THEN now() ELSE activated_at END")
	}
	if len(set.sets) == 0 {
		return s.Automation(ctx, companyID, id)
	}
	set.sets = append(set.sets, "updated_at = now()")
	tag, err := s.db.Exec(ctx, `UPDATE crm_automations SET `+strings.Join(set.sets, ", ")+
		` WHERE company_id = `+set.arg(companyID)+` AND id = `+set.arg(id), set.args...)
	if err != nil {
		return Automation{}, err
	}
	if tag.RowsAffected() == 0 {
		return Automation{}, ErrNotFound
	}
	return s.Automation(ctx, companyID, id)
}

func (s *PgStore) DeleteAutomation(ctx context.Context, companyID, id string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM crm_automations WHERE company_id = $1 AND id = $2`, companyID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *PgStore) AutomationRuns(ctx context.Context, companyID, id string, limit int) ([]AutomationRun, error) {
	rows, err := s.db.Query(ctx, `SELECT r.id, d.id::text, d.title, r.status, coalesce(r.error, ''), r.created_at, r.finished_at
		FROM crm_automation_runs r LEFT JOIN crm_deals d ON d.id = r.entity_id AND d.deleted_at IS NULL
		WHERE r.company_id = $1 AND r.automation_id = $2 ORDER BY r.id DESC LIMIT $3`, companyID, id, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AutomationRun, error) {
		var x AutomationRun
		var did, dtitle *string
		err := r.Scan(&x.ID, &did, &dtitle, &x.Status, &x.Error, &x.CreatedAt, &x.Finished)
		x.Deal = refOf(did, dtitle)
		return x, err
	})
	if out == nil {
		out = []AutomationRun{}
	}
	return out, err
}

/* ── Service (screens) ──────────────────────────────────────────────────── */

func (s *Service) automationsPg(u auth.User) (*PgStore, error) {
	if err := canConfigure(u); err != nil {
		return nil, err
	}
	return s.pgStore()
}

func (s *Service) Automations(ctx context.Context, u auth.User) ([]Automation, error) {
	pg, err := s.automationsPg(u)
	if err != nil {
		return nil, err
	}
	return pg.Automations(ctx, u.CompanyID)
}

func cleanAutomationName(v string) (string, error) {
	return cleanName(v, 80, "name", "um nome para a automação")
}

func (s *Service) CreateAutomation(ctx context.Context, u auth.User, f AutomationFields) (Automation, error) {
	pg, err := s.automationsPg(u)
	if err != nil {
		return Automation{}, err
	}
	if f.Name == nil || f.Trigger == nil || f.Action == nil {
		return Automation{}, &FieldError{"name", "Preencha o nome, o “quando” e o “então”."}
	}
	a := Automation{Trigger: *f.Trigger, Action: *f.Action, Active: f.Active == nil || *f.Active}
	if a.Name, err = cleanAutomationName(*f.Name); err != nil {
		return Automation{}, err
	}
	if err := s.cleanTrigger(ctx, u.CompanyID, &a.Trigger); err != nil {
		return Automation{}, err
	}
	if err := s.cleanAction(ctx, u.CompanyID, &a.Action); err != nil {
		return Automation{}, err
	}
	return pg.CreateAutomation(ctx, u.CompanyID, u.ID, a)
}

func (s *Service) UpdateAutomation(ctx context.Context, u auth.User, id string, f AutomationFields) (Automation, error) {
	pg, err := s.automationsPg(u)
	if err != nil {
		return Automation{}, err
	}
	if f.Name != nil {
		n, err := cleanAutomationName(*f.Name)
		if err != nil {
			return Automation{}, err
		}
		f.Name = &n
	}
	if f.Trigger != nil {
		if err := s.cleanTrigger(ctx, u.CompanyID, f.Trigger); err != nil {
			return Automation{}, err
		}
	}
	if f.Action != nil {
		if err := s.cleanAction(ctx, u.CompanyID, f.Action); err != nil {
			return Automation{}, err
		}
	}
	return pg.UpdateAutomation(ctx, u.CompanyID, id, f)
}

func (s *Service) DeleteAutomation(ctx context.Context, u auth.User, id string) error {
	pg, err := s.automationsPg(u)
	if err != nil {
		return err
	}
	return pg.DeleteAutomation(ctx, u.CompanyID, id)
}

func (s *Service) AutomationRuns(ctx context.Context, u auth.User, id string) ([]AutomationRun, error) {
	pg, err := s.automationsPg(u)
	if err != nil {
		return nil, err
	}
	if _, err := pg.Automation(ctx, u.CompanyID, id); err != nil {
		return nil, err
	}
	return pg.AutomationRuns(ctx, u.CompanyID, id, 30)
}

/* ── Engine ─────────────────────────────────────────────────────────────── */

// RunAutomations runs the engine until ctx ends.
func (s *Service) RunAutomations(ctx context.Context) {
	if s.pg == nil {
		return
	}
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		if err := s.AutomationTick(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("automations failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// AutomationTick is one pass: new events, stale deals, then what is pending.
func (s *Service) AutomationTick(ctx context.Context) error {
	for {
		n, err := s.pg.claimFromEvents(ctx)
		if err != nil {
			return err
		}
		if n < autoEventBatch {
			break
		}
	}
	if err := s.pg.claimStale(ctx); err != nil {
		return err
	}
	return s.runPending(ctx)
}

const autoEventBatch = 500

type ruleRef struct {
	id      string
	trigger Trigger
}

// matches says whether an event fires a rule, and the run's unique key.
func matches(t Trigger, typ, actorKind string, data map[string]any) (string, bool) {
	str := func(k string) string { v, _ := data[k].(string); return v }
	switch t.Type {
	case "deal_created":
		if typ != "deal.created" {
			return "", false
		}
		switch t.By {
		case "integration":
			return "created", actorKind == "integration"
		case "person":
			return "created", actorKind == "user"
		}
		return "created", true
	case "stage_entered":
		// A deal created right in the stage also entered it.
		if (typ == "deal.stage_changed" && str("toId") == t.StageID) || (typ == "deal.created" && str("stageId") == t.StageID) {
			return "stage:" + t.StageID, true
		}
	case "deal_won":
		return "won", typ == "deal.won"
	case "deal_lost":
		return "lost", typ == "deal.lost"
	}
	return "", false
}

// claimFromEvents reads the next events and records a pending run for every
// rule they fire. Returns how many events it read.
func (s *PgStore) claimFromEvents(ctx context.Context) (int, error) {
	var count int
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var cursor int64
		if err := tx.QueryRow(ctx, `SELECT last_event_id FROM automation_state FOR UPDATE`).Scan(&cursor); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, company_id::text, entity_type, entity_id::text, type, actor_kind, data
			FROM crm_events WHERE id > $1 ORDER BY id LIMIT $2`, cursor, autoEventBatch)
		if err != nil {
			return err
		}
		type ev struct {
			id                                       int64
			company, entityType, entityID, typ, kind string
			data                                     map[string]any
		}
		evs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ev, error) {
			var e ev
			var raw []byte
			err := r.Scan(&e.id, &e.company, &e.entityType, &e.entityID, &e.typ, &e.kind, &raw)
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
		rules := map[string][]ruleRef{} // company → active rules (loaded once per batch)
		for _, e := range evs {
			if e.entityType != "deal" || !strings.HasPrefix(e.typ, "deal.") {
				continue
			}
			list, ok := rules[e.company]
			if !ok {
				r, err := tx.Query(ctx, `SELECT id::text, trigger FROM crm_automations
					WHERE company_id = $1 AND active AND trigger->>'type' <> 'deal_stale'`, e.company)
				if err != nil {
					return err
				}
				if list, err = pgx.CollectRows(r, func(r pgx.CollectableRow) (ruleRef, error) {
					var x ruleRef
					return x, r.Scan(&x.id, &x.trigger)
				}); err != nil {
					return err
				}
				rules[e.company] = list
			}
			for _, rule := range list {
				if by, _ := e.data["automation"].(string); by == rule.id {
					continue // a rule never fires itself
				}
				key, ok := matches(rule.trigger, e.typ, e.kind, e.data)
				if !ok {
					continue
				}
				if _, err := tx.Exec(ctx, `INSERT INTO crm_automation_runs (company_id, automation_id, entity_id, event_id, trigger_key)
					VALUES ($1, $2, $3, $4, $5) ON CONFLICT (automation_id, entity_id, trigger_key) DO NOTHING`,
					e.company, rule.id, e.entityID, e.id, key); err != nil {
					return err
				}
			}
		}
		_, err = tx.Exec(ctx, `UPDATE automation_state SET last_event_id = $1`, evs[len(evs)-1].id)
		return err
	})
	return count, err
}

// claimStale records a pending run for each open deal that has sat in its
// stage for the rule's days. A deal is counted once per stay in a stage, and
// only if it went stale after the rule was (last) turned on.
func (s *PgStore) claimStale(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO crm_automation_runs (company_id, automation_id, entity_id, trigger_key)
		SELECT a.company_id, a.id, d.id, 'stale:' || floor(extract(epoch FROM d.stage_changed_at))::bigint
		FROM crm_automations a
		JOIN crm_deals d ON d.company_id = a.company_id AND d.status = 'open' AND d.deleted_at IS NULL
		WHERE a.active AND a.trigger->>'type' = 'deal_stale'
		  AND (coalesce(a.trigger->>'stageId', '') = '' OR d.stage_id::text = a.trigger->>'stageId')
		  AND d.stage_changed_at + make_interval(days => (a.trigger->>'days')::int) <= now()
		  AND d.stage_changed_at + make_interval(days => (a.trigger->>'days')::int) > a.activated_at
		ON CONFLICT (automation_id, entity_id, trigger_key) DO NOTHING`)
	return err
}

type pendingRun struct {
	id                    int64
	company, rule, dealID string
	key                   string
	attempts              int
	name                  string
	active                bool
	trigger               Trigger
	action                Action
}

// errHoldBack: the run waits for the next pass (WhatsApp limit per minute).
var errHoldBack = errors.New("held back")

func (s *Service) runPending(ctx context.Context) error {
	rows, err := s.pg.db.Query(ctx, `
		UPDATE crm_automation_runs r SET claimed_at = now(), attempts = r.attempts + 1
		FROM crm_automations a
		WHERE a.id = r.automation_id AND r.id IN (
			SELECT id FROM crm_automation_runs WHERE status = 'pending'
			AND (claimed_at IS NULL OR claimed_at < now() - interval '2 minutes')
			ORDER BY id LIMIT 50 FOR UPDATE SKIP LOCKED)
		RETURNING r.id, r.company_id::text, r.automation_id::text, r.entity_id::text, r.trigger_key, r.attempts,
			a.name, a.active, a.trigger, a.action`)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pendingRun, error) {
		var p pendingRun
		return p, r.Scan(&p.id, &p.company, &p.rule, &p.dealID, &p.key, &p.attempts, &p.name, &p.active, &p.trigger, &p.action)
	})
	if err != nil {
		return err
	}
	// Who the deal belongs to is settled first, so "para o responsável" tasks
	// and notices of the same moment go to the new owner.
	slices.SortStableFunc(runs, func(a, b pendingRun) int {
		if (a.action.Type == "assign") != (b.action.Type == "assign") {
			if a.action.Type == "assign" {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.id, b.id)
	})
	for _, run := range runs {
		status, msg := "ok", ""
		err := s.execRun(ctx, run)
		var skip *skipError
		switch {
		case errors.Is(err, errHoldBack) && run.attempts < autoMaxAttempts:
			if _, err := s.pg.db.Exec(ctx, `UPDATE crm_automation_runs SET claimed_at = NULL WHERE id = $1`, run.id); err != nil {
				return err
			}
			continue
		case errors.Is(err, errHoldBack):
			status, msg = "failed", "Muitas mensagens automáticas seguidas; esta não foi enviada."
		case errors.As(err, &skip):
			status, msg = "skipped", skip.reason
		case err != nil:
			status, msg = "failed", autoErrText(err)
			s.log.WarnContext(ctx, "automation run failed", "rule", run.rule, "err", err)
		}
		if _, err := s.pg.db.Exec(ctx, `UPDATE crm_automation_runs SET status = $2, error = nullif($3, ''), finished_at = now() WHERE id = $1`,
			run.id, status, cut(msg, 500)); err != nil {
			return err
		}
		if status == "failed" {
			s.automationFailed(ctx, run, msg)
		}
	}
	return nil
}

// skipError: nothing to do any more (the deal moved on); not a failure.
type skipError struct{ reason string }

func (e *skipError) Error() string { return e.reason }

func autoErrText(err error) string {
	var fe *FieldError
	var se *SendError
	switch {
	case errors.As(err, &fe):
		return fe.Message
	case errors.As(err, &se):
		return se.Message
	case errors.Is(err, ErrInvalidRef):
		return "Algum item da automação não existe mais (etapa, pessoa ou negociação)."
	}
	return "Algo deu errado ao rodar a automação."
}

// render fills {{nome}} (the client's first name) and {{negociacao}}.
func render(text string, d Deal) string {
	name := ""
	if d.Contact != nil {
		name, _, _ = strings.Cut(strings.TrimSpace(d.Contact.Name), " ")
	} else if d.Organization != nil {
		name = d.Organization.Name
	}
	return varRe.ReplaceAllStringFunc(text, func(m string) string {
		if strings.Contains(m, "nome") {
			return name
		}
		return d.Title
	})
}

func (s *Service) execRun(ctx context.Context, run pendingRun) error {
	if !run.active {
		return &skipError{"A automação foi desligada antes de rodar."}
	}
	d, err := s.pg.Deal(ctx, run.company, run.dealID)
	if errors.Is(err, ErrNotFound) {
		return &skipError{"A negociação foi excluída."}
	} else if err != nil {
		return err
	}
	switch run.trigger.Type {
	case "stage_entered", "deal_stale", "deal_created":
		if d.Status != StatusOpen {
			return &skipError{"A negociação já tinha sido finalizada."}
		}
	}
	if run.trigger.Type == "deal_stale" && run.key != fmt.Sprintf("stale:%d", d.StageChangedAt.Unix()) {
		return &skipError{"A negociação mudou de etapa."}
	}
	a := Actor{Name: "Automação “" + run.name + "”", Automation: run.rule}
	act := run.action
	switch act.Type {
	case "create_task":
		owner := act.Owner
		if owner == "deal_owner" {
			owner = ""
			if d.Owner != nil {
				owner = d.Owner.ID
			}
		}
		kind, title := act.Kind, render(act.Title, d)
		due := time.Now().Add(time.Duration(act.DueInMinutes) * time.Minute).UTC().Format(time.RFC3339)
		f := TaskFields{Kind: &kind, Title: &title, DueAt: &due, DealID: &d.ID}
		if owner != "" {
			f.OwnerID = &owner
		}
		if err := normalizeTask(&f, true); err != nil {
			return err
		}
		at, _ := time.Parse(time.RFC3339, due)
		_, err := s.pg.CreateTask(ctx, run.company, a, f, at)
		return err

	case "send_whatsapp":
		if d.Contact == nil {
			return &FieldError{"text", "A negociação não tem contato para receber a mensagem."}
		}
		c, err := s.store.Contact(ctx, run.company, d.Contact.ID)
		if err != nil {
			return err
		}
		if c.Phone == "" {
			return &FieldError{"text", "O contato " + c.Name + " não tem telefone cadastrado."}
		}
		if s.msgs == nil {
			return &FieldError{"text", "O WhatsApp não está disponível neste servidor."}
		}
		if s.autoWA == nil || !s.autoWA.Allow(run.company) {
			return errHoldBack
		}
		text := render(act.Text, d)
		m, err := s.deliverWhatsApp(ctx, run.company, a, "", c, text)
		if err != nil {
			return err
		}
		if m.Status == "failed" {
			return &SendError{"O WhatsApp recusou a mensagem: " + m.Error}
		}
		return s.pg.automationRan(ctx, run.company, a, d, "enviou WhatsApp: “"+truncate(text, 120)+"”")

	case "assign":
		to := act.UserID
		if act.Mode == "round_robin" {
			if to, err = s.pg.nextInRotation(ctx, run.company, run.rule, act.UserIDs); err != nil {
				return err
			}
		}
		if d.Owner != nil && d.Owner.ID == to {
			return nil
		}
		_, err := s.pg.UpdateDeal(ctx, run.company, a, d.ID, DealChange{OwnerID: &to})
		return err

	case "notify":
		var to []string
		switch act.To {
		case "deal_owner":
			if d.Owner != nil {
				to = []string{d.Owner.ID}
			} else if to, err = s.pg.managerIDs(ctx, run.company); err != nil {
				return err
			}
		case "managers":
			if to, err = s.pg.managerIDs(ctx, run.company); err != nil {
				return err
			}
		default:
			to = []string{act.To}
		}
		text := render(act.Text, d)
		if err := s.pg.bell(ctx, run.company, to, "automation", text, run.name+" · "+d.Title, "deal", d.ID); err != nil {
			return err
		}
		return s.pg.automationRan(ctx, run.company, a, d, "avisou no sino: “"+truncate(text, 120)+"”")
	}
	return fmt.Errorf("unknown action %q", act.Type)
}

// automationFailed records the failure on the deal and rings the bell of its
// owner (or the managers): an automation that silently stops is worse than none.
func (s *Service) automationFailed(ctx context.Context, run pendingRun, msg string) {
	d, err := s.pg.Deal(ctx, run.company, run.dealID)
	if err != nil {
		return
	}
	a := Actor{Name: "Automação “" + run.name + "”", Automation: run.rule}
	_ = pgx.BeginFunc(ctx, s.pg.db, func(tx pgx.Tx) error {
		return emit(ctx, tx, run.company, a, "deal", d.ID, "automation.failed", map[string]any{"target": d.Title, "rule": run.name, "error": msg})
	})
	to := []string{}
	if d.Owner != nil {
		to = append(to, d.Owner.ID)
	} else if to, err = s.pg.managerIDs(ctx, run.company); err != nil {
		return
	}
	_ = s.pg.bell(ctx, run.company, to, "automation", "A automação “"+run.name+"” não funcionou em "+d.Title, msg, "deal", d.ID)
}

func (s *PgStore) automationRan(ctx context.Context, companyID string, a Actor, d Deal, what string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		return emit(ctx, tx, companyID, a, "deal", d.ID, "automation.ran", map[string]any{"target": d.Title, "what": what})
	})
}

// nextInRotation hands out deals in turn: the rule's people, or every active seller.
func (s *PgStore) nextInRotation(ctx context.Context, companyID, ruleID string, ids []string) (string, error) {
	var people []string
	var err error
	if len(ids) > 0 {
		rows, err := s.db.Query(ctx, `SELECT id::text FROM users WHERE company_id = $1 AND status = 'active' AND id::text = ANY ($2)
			ORDER BY array_position($2, id::text)`, companyID, ids)
		if err != nil {
			return "", err
		}
		people, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return "", err
		}
	} else {
		rows, err := s.db.Query(ctx, `SELECT id::text FROM users WHERE company_id = $1 AND status = 'active' AND role = 'seller' ORDER BY created_at, id`, companyID)
		if err != nil {
			return "", err
		}
		if people, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return "", err
		}
	}
	if len(people) == 0 {
		return "", &FieldError{"action.userIds", "Não há vendedores ativos para o rodízio."}
	}
	var n int64
	if err = s.db.QueryRow(ctx, `UPDATE crm_automations SET rotation = rotation + 1 WHERE id = $1 RETURNING rotation - 1`, ruleID).Scan(&n); err != nil {
		return "", err
	}
	return people[n%int64(len(people))], nil
}

func (s *PgStore) managerIDs(ctx context.Context, companyID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text FROM users WHERE company_id = $1 AND status = 'active' AND role IN ('admin', 'manager')`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// bell puts a notification under each person's bell (only active people of the company).
func (s *PgStore) bell(ctx context.Context, companyID string, to []string, kind, title, body, entityType, entityID string) error {
	if len(to) == 0 {
		return nil
	}
	_, err := s.db.Exec(ctx, `INSERT INTO notifications (company_id, user_id, kind, title, body, entity_type, entity_id, created_at)
		SELECT $1, u.id, $3, $4, nullif($5, ''), $6, $7::uuid, clock_timestamp() FROM users u
		WHERE u.company_id = $1 AND u.status = 'active' AND u.id::text = ANY ($2)`,
		companyID, to, kind, cut(title, 200), cut(body, 300), entityType, entityID)
	return err
}

/* ── HTTP ───────────────────────────────────────────────────────────────── */

func (h *Handler) automationRoutes(handle func(string, httpx.HandlerFunc)) {
	handle("GET /api/crm/automations", h.automations)
	handle("POST /api/crm/automations", h.createAutomation)
	handle("PATCH /api/crm/automations/{id}", h.updateAutomation)
	handle("DELETE /api/crm/automations/{id}", h.deleteAutomation)
	handle("GET /api/crm/automations/{id}/runs", h.automationRuns)
}

func (h *Handler) automations(w http.ResponseWriter, r *http.Request) error {
	list, err := h.svc.Automations(r.Context(), actor(r))
	return write(w, http.StatusOK, "automations", list, err)
}

func (h *Handler) createAutomation(w http.ResponseWriter, r *http.Request) error {
	var in AutomationFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	a, err := h.svc.CreateAutomation(r.Context(), actor(r), in)
	return write(w, http.StatusCreated, "automation", a, err)
}

func (h *Handler) updateAutomation(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in AutomationFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	a, err := h.svc.UpdateAutomation(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "automation", a, err)
}

func (h *Handler) deleteAutomation(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := h.svc.DeleteAutomation(r.Context(), actor(r), id); err != nil {
		return mapErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) automationRuns(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	runs, err := h.svc.AutomationRuns(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "runs", runs, err)
}
