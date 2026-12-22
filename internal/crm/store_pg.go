package crm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/secret"
)

type PgStore struct {
	db *pgxpool.Pool
	// box encrypts the credentials kept in the database (nil: plain text).
	box *secret.Box
}

func NewPgStore(db *pgxpool.Pool) *PgStore { return &PgStore{db: db} }

// querier is a pool or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

/* ── Helpers ────────────────────────────────────────────────────────────── */

// nz: nil pointer or "" → SQL NULL.
func nz(p *string) any {
	if p == nil || *p == "" {
		return nil
	}
	return *p
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// searchTerm prepares a query for "search_text LIKE '%' || crm_norm($n) || '%'":
// phone-like input ("(11) 9888") is matched by its digits.
func searchTerm(q string) string {
	q = strings.TrimSpace(q)
	if d := Digits(q); len(d) >= 3 && strings.IndexFunc(q, func(r rune) bool {
		return !(r >= '0' && r <= '9') && !strings.ContainsRune(" ()-+./", r)
	}) < 0 {
		q = strings.TrimLeft(d, "0")
		if q == "" {
			q = d
		}
	}
	return likeEscape(q)
}

func uniqueViolation(err error, constraint string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == constraint
}

func emit(ctx context.Context, q querier, companyID string, a Actor, entityType, entityID, typ string, data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	kind, actorID := "user", any(nil)
	if a.UserID != "" {
		actorID = a.UserID
	}
	if a.Integration != "" {
		kind = "integration"
		data["integration"] = a.Integration
	} else if a.UserID == "" {
		kind = "system"
	}
	if a.Automation != "" {
		data["automation"] = a.Automation
	}
	_, err := q.Exec(ctx, `INSERT INTO crm_events (company_id, entity_type, entity_id, type, actor_id, actor_kind, actor_name, data)
		VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), $8)`, companyID, entityType, entityID, typ, actorID, kind, a.Name, data)
	return err
}

// belongs checks that id is a live row of table in the company.
func belongs(ctx context.Context, q querier, table, companyID, id string) error {
	var sql string
	switch table {
	case "crm_contacts", "crm_organizations":
		sql = `SELECT EXISTS (SELECT 1 FROM ` + table + ` WHERE id = $1 AND company_id = $2 AND deleted_at IS NULL)`
	case "crm_sources", "crm_loss_reasons", "crm_pipelines":
		sql = `SELECT EXISTS (SELECT 1 FROM ` + table + ` WHERE id = $1 AND company_id = $2)`
	case "users":
		sql = `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND company_id = $2 AND status = 'active')`
	default:
		return fmt.Errorf("belongs: unknown table %s", table)
	}
	var ok bool
	if err := q.QueryRow(ctx, sql, id, companyID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrInvalidRef
	}
	return nil
}

func person(id, name, pic *string) *Person {
	if id == nil {
		return nil
	}
	return &Person{ID: *id, Name: str(name), Picture: str(pic)}
}

func refOf(id, name *string) *Ref {
	if id == nil {
		return nil
	}
	return &Ref{ID: *id, Name: str(name)}
}

// setList builds "col = $n" lists for dynamic UPDATEs.
type setList struct {
	sets []string
	args []any
}

func (s *setList) add(col string, v any) {
	s.args = append(s.args, v)
	s.sets = append(s.sets, fmt.Sprintf("%s = $%d", col, len(s.args)))
}

func (s *setList) arg(v any) string {
	s.args = append(s.args, v)
	return fmt.Sprintf("$%d", len(s.args))
}

/* ── Defaults ───────────────────────────────────────────────────────────── */

var (
	defaultStages      = []string{"Sem contato", "Contato feito", "Identificação do interesse", "Apresentação", "Proposta enviada"}
	defaultSources     = []string{"Indicação", "Site", "Instagram", "WhatsApp", "Google", "Prospecção ativa", "Evento", "Outro"}
	defaultLossReasons = []string{"Preço", "Escolheu o concorrente", "Sem resposta do cliente", "Sem orçamento no momento", "Não era o momento", "O produto não atende", "Outro"}
)

// EnsureDefaults gives a company its first funil, fontes and motivos de perda
// the first time the CRM is opened.
func (s *PgStore) EnsureDefaults(ctx context.Context, companyID string) error {
	var has bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_pipelines WHERE company_id = $1)`, companyID).Scan(&has); err != nil || has {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('crm_defaults:' || $1))`, companyID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_pipelines WHERE company_id = $1)`, companyID).Scan(&has); err != nil || has {
			return err
		}
		var pid string
		if err := tx.QueryRow(ctx, `INSERT INTO crm_pipelines (company_id, name) VALUES ($1, 'Funil de vendas') RETURNING id::text`, companyID).Scan(&pid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO crm_stages (company_id, pipeline_id, name, position)
			SELECT $1, $2, name, ord - 1 FROM unnest($3::text[]) WITH ORDINALITY AS t(name, ord)`, companyID, pid, defaultStages); err != nil {
			return err
		}
		for table, names := range map[string][]string{"crm_sources": defaultSources, "crm_loss_reasons": defaultLossReasons} {
			if _, err := tx.Exec(ctx, `INSERT INTO `+table+` (company_id, name, position)
				SELECT $1, name, ord - 1 FROM unnest($2::text[]) WITH ORDINALITY AS t(name, ord)
				WHERE NOT EXISTS (SELECT 1 FROM `+table+` WHERE company_id = $1)`, companyID, names); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *PgStore) Pipelines(ctx context.Context, companyID string) ([]Pipeline, error) {
	rows, err := s.db.Query(ctx, `
		SELECT p.id::text, p.name, p.position, s.id::text, s.name, s.position
		FROM crm_pipelines p JOIN crm_stages s ON s.pipeline_id = p.id
		WHERE p.company_id = $1
		ORDER BY p.position, p.created_at, s.position, s.created_at`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Pipeline{}
	for rows.Next() {
		var p Pipeline
		var st Stage
		if err := rows.Scan(&p.ID, &p.Name, &p.Position, &st.ID, &st.Name, &st.Position); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != p.ID {
			p.Stages = []Stage{}
			out = append(out, p)
		}
		out[len(out)-1].Stages = append(out[len(out)-1].Stages, st)
	}
	return out, rows.Err()
}

func (s *PgStore) refs(ctx context.Context, table, companyID string) ([]Ref, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text, name FROM `+table+`
		WHERE company_id = $1 AND archived_at IS NULL ORDER BY position, name`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Ref, error) {
		var x Ref
		return x, r.Scan(&x.ID, &x.Name)
	})
}

func (s *PgStore) Sources(ctx context.Context, companyID string) ([]Ref, error) {
	return s.refs(ctx, "crm_sources", companyID)
}

func (s *PgStore) LossReasons(ctx context.Context, companyID string) ([]Ref, error) {
	return s.refs(ctx, "crm_loss_reasons", companyID)
}

func (s *PgStore) Users(ctx context.Context, companyID string) ([]Person, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text, name, coalesce(picture_url, '') FROM users
		WHERE company_id = $1 AND status = 'active' ORDER BY name`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Person, error) {
		var p Person
		return p, r.Scan(&p.ID, &p.Name, &p.Picture)
	})
}

/* ── Negociações ────────────────────────────────────────────────────────── */

const dealSelect = `
	SELECT d.id::text, d.pipeline_id::text, d.stage_id::text, d.title, d.value_cents,
	       c.id::text, c.name, c.phone, c.email::text,
	       o.id::text, o.name,
	       u.id::text, u.name, u.picture_url,
	       src.id::text, src.name,
	       d.rating, d.status,
	       lr.id::text, lr.name, coalesce(d.lost_note, ''),
	       to_char(d.expected_close_on, 'YYYY-MM-DD'),
	       d.position, d.stage_changed_at, d.closed_at, d.created_at, d.updated_at, d.custom,
	       nt.id::text, nt.title, nt.kind, nt.due_at,
	       (SELECT count(*) FROM crm_deal_products dp WHERE dp.deal_id = d.id)
	FROM crm_deals d
	LEFT JOIN LATERAL (
		SELECT t.id, t.title, t.kind, t.due_at FROM crm_tasks t
		WHERE t.deal_id = d.id AND t.done_at IS NULL AND t.deleted_at IS NULL
		ORDER BY t.due_at LIMIT 1
	) nt ON true
	LEFT JOIN crm_contacts c ON c.id = d.contact_id AND c.deleted_at IS NULL
	LEFT JOIN crm_organizations o ON o.id = d.organization_id AND o.deleted_at IS NULL
	LEFT JOIN users u ON u.id = d.owner_id
	LEFT JOIN crm_sources src ON src.id = d.source_id
	LEFT JOIN crm_loss_reasons lr ON lr.id = d.loss_reason_id`

func scanDeal(row pgx.Row) (Deal, error) {
	var d Deal
	var cID, cName, cPhone, cEmail, oID, oName, uID, uName, uPic, sID, sName, lrID, lrName *string
	var ntID, ntTitle, ntKind *string
	var ntDue *time.Time
	err := row.Scan(&d.ID, &d.PipelineID, &d.StageID, &d.Title, &d.ValueCents,
		&cID, &cName, &cPhone, &cEmail, &oID, &oName, &uID, &uName, &uPic, &sID, &sName,
		&d.Rating, &d.Status, &lrID, &lrName, &d.LostNote, &d.ExpectedCloseOn,
		&d.Position, &d.StageChangedAt, &d.ClosedAt, &d.CreatedAt, &d.UpdatedAt, &d.Custom,
		&ntID, &ntTitle, &ntKind, &ntDue, &d.Products)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	if ntID != nil && ntDue != nil {
		d.NextTask = &TaskBrief{ID: *ntID, Title: str(ntTitle), Kind: str(ntKind), DueAt: *ntDue}
	}
	if cID != nil {
		d.Contact = &ContactRef{ID: *cID, Name: str(cName), Phone: str(cPhone), Email: str(cEmail)}
	}
	d.Organization = refOf(oID, oName)
	d.Owner = person(uID, uName, uPic)
	d.Source = refOf(sID, sName)
	d.LossReason = refOf(lrID, lrName)
	return d, err
}

func (s *PgStore) Deals(ctx context.Context, companyID string, f DealFilter) ([]Deal, error) {
	var w setList
	where := []string{"d.company_id = " + w.arg(companyID), "d.deleted_at IS NULL"}
	if f.PipelineID != "" {
		where = append(where, "d.pipeline_id = "+w.arg(f.PipelineID))
	}
	if f.Status != "" {
		where = append(where, "d.status = "+w.arg(string(f.Status)))
	}
	if f.OwnerID != "" {
		where = append(where, "d.owner_id = "+w.arg(f.OwnerID))
	}
	if f.ContactID != "" {
		where = append(where, "d.contact_id = "+w.arg(f.ContactID))
	}
	if f.OrganizationID != "" {
		where = append(where, "d.organization_id = "+w.arg(f.OrganizationID))
	}
	if f.SourceID != "" {
		where = append(where, "d.source_id = "+w.arg(f.SourceID))
	}
	if f.MinRating > 0 {
		where = append(where, "d.rating >= "+w.arg(f.MinRating))
	}
	switch f.Attention {
	case "no_task":
		where = append(where, "nt.id IS NULL")
	case "overdue":
		where = append(where, "nt.due_at < now()")
	case "stale":
		where = append(where, "d.stage_changed_at < now() - interval '7 days'")
	}
	if f.Query != "" {
		p := w.arg(searchTerm(f.Query))
		where = append(where, fmt.Sprintf(`(crm_norm(d.title) LIKE '%%' || crm_norm(%[1]s) || '%%'
			OR c.search_text LIKE '%%' || crm_norm(%[1]s) || '%%'
			OR o.search_text LIKE '%%' || crm_norm(%[1]s) || '%%')`, p))
	}
	order := "d.position, d.created_at DESC"
	if f.Status != StatusOpen {
		order = "coalesce(d.closed_at, d.updated_at) DESC"
	}
	rows, err := s.db.Query(ctx, dealSelect+" WHERE "+strings.Join(where, " AND ")+
		" ORDER BY "+order+" LIMIT "+w.arg(f.Limit), w.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Deal, error) { return scanDeal(r) })
}

func (s *PgStore) Deal(ctx context.Context, companyID, id string) (Deal, error) {
	return getDeal(ctx, s.db, companyID, id)
}

func getDeal(ctx context.Context, q querier, companyID, id string) (Deal, error) {
	return scanDeal(q.QueryRow(ctx, dealSelect+` WHERE d.company_id = $1 AND d.id = $2 AND d.deleted_at IS NULL`, companyID, id))
}

// topPosition is a position above every open deal of the stage.
func topPosition(ctx context.Context, q querier, stageID string) (float64, error) {
	var p float64
	err := q.QueryRow(ctx, `SELECT coalesce(min(position), 0) - 1 FROM crm_deals
		WHERE stage_id = $1 AND status = 'open' AND deleted_at IS NULL`, stageID).Scan(&p)
	return p, err
}

func (s *PgStore) CreateDeal(ctx context.Context, companyID string, a Actor, n NewDeal) (Deal, error) {
	var out Deal
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// Where it goes: the stage asked for, else the first stage of the funil.
		pipelineID, stageID := n.PipelineID, n.StageID
		if stageID != "" {
			var pid string
			err := tx.QueryRow(ctx, `SELECT pipeline_id::text FROM crm_stages WHERE id = $1 AND company_id = $2`, stageID, companyID).Scan(&pid)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && pipelineID != "" && pid != pipelineID) {
				return ErrInvalidRef
			} else if err != nil {
				return err
			}
			pipelineID = pid
		} else {
			err := tx.QueryRow(ctx, `
				SELECT p.id::text, s.id::text FROM crm_pipelines p JOIN crm_stages s ON s.pipeline_id = p.id
				WHERE p.company_id = $1 AND ($2 = '' OR p.id::text = $2)
				ORDER BY p.position, p.created_at, s.position, s.created_at LIMIT 1`, companyID, pipelineID).Scan(&pipelineID, &stageID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidRef
			} else if err != nil {
				return err
			}
		}
		for _, c := range []struct{ table, id string }{
			{"crm_contacts", n.ContactID}, {"crm_organizations", n.OrganizationID}, {"users", n.OwnerID}, {"crm_sources", n.SourceID},
		} {
			if c.id != "" {
				if err := belongs(ctx, tx, c.table, companyID, c.id); err != nil {
					return err
				}
			}
		}

		orgID, contactID := n.OrganizationID, n.ContactID
		if n.Organization != nil {
			id, err := insertOrganization(ctx, tx, companyID, a, *n.Organization)
			if err != nil {
				return err
			}
			orgID = id
		}
		if n.Contact != nil {
			c := *n.Contact
			if orgID != "" && (c.OrganizationID == nil || *c.OrganizationID == "") {
				c.OrganizationID = &orgID
			}
			id, err := insertContact(ctx, tx, companyID, a, c)
			if err != nil {
				return err
			}
			contactID = id
		}
		// An existing contact brings their company along.
		if orgID == "" && contactID != "" {
			if err := tx.QueryRow(ctx, `SELECT coalesce(organization_id::text, '') FROM crm_contacts WHERE id = $1`, contactID).Scan(&orgID); err != nil {
				return err
			}
		}

		pos, err := topPosition(ctx, tx, stageID)
		if err != nil {
			return err
		}
		var id string
		err = tx.QueryRow(ctx, `
			INSERT INTO crm_deals (company_id, pipeline_id, stage_id, title, value_cents, contact_id, organization_id,
			                       owner_id, source_id, rating, expected_close_on, position, created_by, custom)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::date, $12, $13, jsonb_strip_nulls($14::jsonb))
			RETURNING id::text`,
			companyID, pipelineID, stageID, n.Title, n.ValueCents, nz(&contactID), nz(&orgID),
			nz(&n.OwnerID), nz(&n.SourceID), n.Rating, nz(&n.ExpectedCloseOn), pos, nz(&a.UserID), customJSON(n.Custom)).Scan(&id)
		if err != nil {
			return err
		}
		if out, err = getDeal(ctx, tx, companyID, id); err != nil {
			return err
		}
		return emit(ctx, tx, companyID, a, "deal", id, "deal.created", map[string]any{
			"target": out.Title, "valueCents": out.ValueCents, "stageId": stageID,
		})
	})
	if uniqueViolation(err, "crm_organizations_cnpj_uidx") {
		return Deal{}, ErrDuplicateCNPJ
	}
	return out, err
}

func stageName(ctx context.Context, q querier, id string) string {
	var n string
	_ = q.QueryRow(ctx, `SELECT name FROM crm_stages WHERE id = $1`, id).Scan(&n)
	return n
}

func (s *PgStore) UpdateDeal(ctx context.Context, companyID string, a Actor, id string, c DealChange) (Deal, error) {
	var out Deal
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		cur, err := scanDeal(tx.QueryRow(ctx, dealSelect+` WHERE d.company_id = $1 AND d.id = $2 AND d.deleted_at IS NULL FOR UPDATE OF d`, companyID, id))
		if err != nil {
			return err
		}
		var set setList
		changed := []string{}
		moved := false
		if c.StageID != nil && *c.StageID != cur.StageID {
			var pid string
			err := tx.QueryRow(ctx, `SELECT pipeline_id::text FROM crm_stages WHERE id = $1 AND company_id = $2`, *c.StageID, companyID).Scan(&pid)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInvalidRef
			} else if err != nil {
				return err
			}
			set.add("stage_id", *c.StageID)
			set.add("pipeline_id", pid)
			set.sets = append(set.sets, "stage_changed_at = now()")
			moved = true
			if c.Position == nil {
				p, err := topPosition(ctx, tx, *c.StageID)
				if err != nil {
					return err
				}
				c.Position = &p
			}
		}
		if c.Position != nil {
			set.add("position", *c.Position)
		}
		if c.Title != nil && *c.Title != cur.Title {
			set.add("title", *c.Title)
			changed = append(changed, "title")
		}
		if c.ValueCents != nil && *c.ValueCents != cur.ValueCents {
			set.add("value_cents", *c.ValueCents)
			changed = append(changed, "value")
		}
		if c.Rating != nil && *c.Rating != cur.Rating {
			set.add("rating", *c.Rating)
			changed = append(changed, "rating")
		}
		if c.ExpectedCloseOn != nil && *c.ExpectedCloseOn != str(cur.ExpectedCloseOn) {
			set.add("expected_close_on", nz(c.ExpectedCloseOn))
			set.sets[len(set.sets)-1] += "::date"
			changed = append(changed, "expectedCloseOn")
		}
		for _, l := range []struct {
			col, table, field string
			v                 *string
		}{
			{"contact_id", "crm_contacts", "contact", c.ContactID},
			{"organization_id", "crm_organizations", "organization", c.OrganizationID},
			{"owner_id", "users", "owner", c.OwnerID},
			{"source_id", "crm_sources", "source", c.SourceID},
		} {
			if l.v == nil {
				continue
			}
			if *l.v != "" {
				if err := belongs(ctx, tx, l.table, companyID, *l.v); err != nil {
					return err
				}
			}
			set.add(l.col, nz(l.v))
			changed = append(changed, l.field)
		}
		if len(c.Custom) > 0 {
			set.sets = append(set.sets, "custom = jsonb_strip_nulls(custom || "+set.arg(c.Custom)+"::jsonb)")
			changed = append(changed, "custom")
		}
		if len(set.sets) == 0 {
			out = cur
			return nil
		}
		set.sets = append(set.sets, "updated_at = now()")
		sql := `UPDATE crm_deals SET ` + strings.Join(set.sets, ", ") + ` WHERE company_id = ` + set.arg(companyID) + ` AND id = ` + set.arg(id)
		if _, err := tx.Exec(ctx, sql, set.args...); err != nil {
			return err
		}
		if moved {
			if err := emit(ctx, tx, companyID, a, "deal", id, "deal.stage_changed", map[string]any{
				"target": cur.Title, "from": stageName(ctx, tx, cur.StageID), "to": stageName(ctx, tx, *c.StageID),
				"fromId": cur.StageID, "toId": *c.StageID,
			}); err != nil {
				return err
			}
		}
		if len(changed) > 0 {
			if err := emit(ctx, tx, companyID, a, "deal", id, "deal.updated", map[string]any{"target": cur.Title, "fields": changed}); err != nil {
				return err
			}
		}
		out, err = getDeal(ctx, tx, companyID, id)
		if err != nil {
			return err
		}
		// The client's conversation follows the negotiation to its new owner,
		// when it was with the old one or with nobody.
		if c.OwnerID != nil && out.Contact != nil && out.Status == StatusOpen {
			old := ""
			if cur.Owner != nil {
				old = cur.Owner.ID
			}
			if old != *c.OwnerID {
				_, err = tx.Exec(ctx, `UPDATE crm_conversations SET assigned_to = nullif($3, '')::uuid, updated_at = now()
					WHERE company_id = $1 AND contact_id = $2 AND (assigned_to IS NULL OR assigned_to::text = $4)`,
					companyID, out.Contact.ID, *c.OwnerID, old)
			}
		}
		return err
	})
	return out, err
}

func (s *PgStore) SetDealStatus(ctx context.Context, companyID string, a Actor, id string, st Status, reasonID, note string) (Deal, error) {
	var out Deal
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var cur Status
		var title, stageID string
		var value int64
		err := tx.QueryRow(ctx, `SELECT status, title, stage_id::text, value_cents FROM crm_deals
			WHERE company_id = $1 AND id = $2 AND deleted_at IS NULL FOR UPDATE`, companyID, id).Scan(&cur, &title, &stageID, &value)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		data := map[string]any{"target": title, "valueCents": value}
		var typ string
		switch {
		case st == StatusWon && cur == StatusOpen:
			typ = "deal.won"
			_, err = tx.Exec(ctx, `UPDATE crm_deals SET status = 'won', closed_at = now(), loss_reason_id = NULL, lost_note = NULL, updated_at = now()
				WHERE id = $1`, id)
		case st == StatusLost && cur == StatusOpen:
			typ = "deal.lost"
			if reasonID != "" {
				if err := belongs(ctx, tx, "crm_loss_reasons", companyID, reasonID); err != nil {
					return err
				}
				var rn string
				_ = tx.QueryRow(ctx, `SELECT name FROM crm_loss_reasons WHERE id = $1`, reasonID).Scan(&rn)
				data["reason"] = rn
			}
			if note != "" {
				data["note"] = note
			}
			_, err = tx.Exec(ctx, `UPDATE crm_deals SET status = 'lost', closed_at = now(), loss_reason_id = $2, lost_note = $3, updated_at = now()
				WHERE id = $1`, id, nz(&reasonID), nz(&note))
		case st == StatusOpen && cur != StatusOpen:
			typ = "deal.reopened"
			var pos float64
			if pos, err = topPosition(ctx, tx, stageID); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE crm_deals SET status = 'open', closed_at = NULL, loss_reason_id = NULL, lost_note = NULL,
				position = $2, updated_at = now() WHERE id = $1`, id, pos)
		default:
			return ErrNotOpen
		}
		if err != nil {
			return err
		}
		if err := emit(ctx, tx, companyID, a, "deal", id, typ, data); err != nil {
			return err
		}
		out, err = getDeal(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

func (s *PgStore) SetDealDeleted(ctx context.Context, companyID string, a Actor, id string, deleted bool, ownerID string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var title string
		err := tx.QueryRow(ctx, `UPDATE crm_deals SET deleted_at = CASE WHEN $3 THEN now() END, updated_at = now()
			WHERE company_id = $1 AND id = $2 AND (deleted_at IS NULL) = $3 AND ($4 = '' OR owner_id::text = $4)
			RETURNING title`, companyID, id, deleted, ownerID).Scan(&title)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		typ := "deal.deleted"
		if !deleted {
			typ = "deal.restored"
		}
		return emit(ctx, tx, companyID, a, "deal", id, typ, map[string]any{"target": title})
	})
}

/* ── Contatos ───────────────────────────────────────────────────────────── */

const contactSelect = `
	SELECT c.id::text, c.name, coalesce(c.email::text, ''), coalesce(c.phone, ''), coalesce(c.job_title, ''),
	       o.id::text, o.name, u.id::text, u.name, u.picture_url,
	       (SELECT count(*) FROM crm_deals d WHERE d.contact_id = c.id AND d.status = 'open' AND d.deleted_at IS NULL),
	       c.filled_by, c.created_at, c.updated_at, c.custom
	FROM crm_contacts c
	LEFT JOIN crm_organizations o ON o.id = c.organization_id AND o.deleted_at IS NULL
	LEFT JOIN users u ON u.id = c.owner_id`

func scanContact(row pgx.Row) (Contact, error) {
	var c Contact
	var oID, oName, uID, uName, uPic *string
	err := row.Scan(&c.ID, &c.Name, &c.Email, &c.Phone, &c.JobTitle, &oID, &oName, &uID, &uName, &uPic,
		&c.OpenDeals, &c.FilledBy, &c.CreatedAt, &c.UpdatedAt, &c.Custom)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	c.Organization = refOf(oID, oName)
	c.Owner = person(uID, uName, uPic)
	return c, err
}

func (s *PgStore) Contacts(ctx context.Context, companyID string, f ListFilter) ([]Contact, error) {
	var w setList
	where := "c.company_id = " + w.arg(companyID) + " AND c.deleted_at IS NULL"
	if f.Query != "" {
		where += " AND c.search_text LIKE '%' || crm_norm(" + w.arg(searchTerm(f.Query)) + ") || '%'"
	}
	if f.OwnerID != "" {
		where += " AND c.owner_id = " + w.arg(f.OwnerID)
	}
	if f.OrganizationID != "" {
		where += " AND c.organization_id = " + w.arg(f.OrganizationID)
	}
	rows, err := s.db.Query(ctx, contactSelect+" WHERE "+where+" ORDER BY c.updated_at DESC, c.id LIMIT "+w.arg(f.Limit)+" OFFSET "+w.arg(f.Offset), w.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Contact, error) { return scanContact(r) })
}

func (s *PgStore) Contact(ctx context.Context, companyID, id string) (Contact, error) {
	return getContact(ctx, s.db, companyID, id)
}

func getContact(ctx context.Context, q querier, companyID, id string) (Contact, error) {
	return scanContact(q.QueryRow(ctx, contactSelect+` WHERE c.company_id = $1 AND c.id = $2 AND c.deleted_at IS NULL`, companyID, id))
}

func insertContact(ctx context.Context, q querier, companyID string, a Actor, f ContactFields) (string, error) {
	if f.OrganizationID != nil && *f.OrganizationID != "" {
		if err := belongs(ctx, q, "crm_organizations", companyID, *f.OrganizationID); err != nil {
			return "", err
		}
	}
	if f.OwnerID != nil && *f.OwnerID != "" {
		if err := belongs(ctx, q, "users", companyID, *f.OwnerID); err != nil {
			return "", err
		}
	}
	var id string
	err := q.QueryRow(ctx, `INSERT INTO crm_contacts (company_id, organization_id, name, email, phone, job_title, owner_id, created_by, custom)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, jsonb_strip_nulls($9::jsonb)) RETURNING id::text`,
		companyID, nz(f.OrganizationID), str(f.Name), nz(f.Email), nz(f.Phone), nz(f.JobTitle), nz(f.OwnerID), nz(&a.UserID), customJSON(f.Custom)).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, emit(ctx, q, companyID, a, "contact", id, "contact.created", map[string]any{"target": str(f.Name)})
}

func (s *PgStore) CreateContact(ctx context.Context, companyID string, a Actor, f ContactFields) (Contact, error) {
	var out Contact
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		id, err := insertContact(ctx, tx, companyID, a, f)
		if err != nil {
			return err
		}
		out, err = getContact(ctx, tx, companyID, id)
		return err
	})
	return out, err
}

func (s *PgStore) UpdateContact(ctx context.Context, companyID string, a Actor, id string, f ContactFields) (Contact, error) {
	var out Contact
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var set setList
		fields := []string{}
		for _, x := range []struct {
			col, key string
			v        *string
			value    any
		}{
			{"name", "name", f.Name, str(f.Name)}, {"email", "email", f.Email, nz(f.Email)},
			{"phone", "phone", f.Phone, nz(f.Phone)}, {"job_title", "jobTitle", f.JobTitle, nz(f.JobTitle)},
			{"organization_id", "organization", f.OrganizationID, nz(f.OrganizationID)}, {"owner_id", "owner", f.OwnerID, nz(f.OwnerID)},
		} {
			if x.v == nil {
				continue
			}
			set.add(x.col, x.value)
			fields = append(fields, x.key)
		}
		if f.OrganizationID != nil && *f.OrganizationID != "" {
			if err := belongs(ctx, tx, "crm_organizations", companyID, *f.OrganizationID); err != nil {
				return err
			}
		}
		if f.OwnerID != nil && *f.OwnerID != "" {
			if err := belongs(ctx, tx, "users", companyID, *f.OwnerID); err != nil {
				return err
			}
		}
		if len(f.Custom) > 0 {
			set.sets = append(set.sets, "custom = jsonb_strip_nulls(custom || "+set.arg(f.Custom)+"::jsonb)")
			fields = append(fields, "custom")
		}
		if len(fields) == 0 {
			return ErrNothingChanged
		}
		// A person typed these: they are no longer "filled automatically".
		set.sets = append(set.sets, "filled_by = filled_by - "+set.arg(fields)+"::text[]", "updated_at = now()")
		tag, err := tx.Exec(ctx, `UPDATE crm_contacts SET `+strings.Join(set.sets, ", ")+
			` WHERE company_id = `+set.arg(companyID)+` AND id = `+set.arg(id)+` AND deleted_at IS NULL`, set.args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if out, err = getContact(ctx, tx, companyID, id); err != nil {
			return err
		}
		return emit(ctx, tx, companyID, a, "contact", id, "contact.updated", map[string]any{"target": out.Name, "fields": fields})
	})
	return out, err
}

func (s *PgStore) SetContactDeleted(ctx context.Context, companyID string, a Actor, id string, deleted bool) error {
	return setDeleted(ctx, s.db, "crm_contacts", "contact", companyID, a, id, deleted)
}

func setDeleted(ctx context.Context, db *pgxpool.Pool, table, entity, companyID string, a Actor, id string, deleted bool) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(ctx, `UPDATE `+table+` SET deleted_at = CASE WHEN $3 THEN now() END, updated_at = now()
			WHERE company_id = $1 AND id = $2 AND (deleted_at IS NULL) = $3 RETURNING name`, companyID, id, deleted).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		typ := entity + ".deleted"
		if !deleted {
			typ = entity + ".restored"
		}
		return emit(ctx, tx, companyID, a, entity, id, typ, map[string]any{"target": name})
	})
}

/* ── Empresas ───────────────────────────────────────────────────────────── */

const orgSelect = `
	SELECT o.id::text, o.name, coalesce(o.legal_name, ''), coalesce(o.cnpj, ''), coalesce(o.email::text, ''),
	       coalesce(o.phone, ''), coalesce(o.website, ''), coalesce(o.segment, ''), coalesce(o.address, ''),
	       coalesce(o.city, ''), coalesce(o.state, ''), u.id::text, u.name, u.picture_url,
	       (SELECT count(*) FROM crm_contacts c WHERE c.organization_id = o.id AND c.deleted_at IS NULL),
	       (SELECT count(*) FROM crm_deals d WHERE d.organization_id = o.id AND d.status = 'open' AND d.deleted_at IS NULL),
	       o.filled_by, o.enriched_at, o.created_at, o.updated_at, o.custom
	FROM crm_organizations o
	LEFT JOIN users u ON u.id = o.owner_id`

func scanOrg(row pgx.Row) (Organization, error) {
	var o Organization
	var uID, uName, uPic *string
	err := row.Scan(&o.ID, &o.Name, &o.LegalName, &o.CNPJ, &o.Email, &o.Phone, &o.Website, &o.Segment, &o.Address,
		&o.City, &o.State, &uID, &uName, &uPic, &o.Contacts, &o.OpenDeals, &o.FilledBy, &o.EnrichedAt, &o.CreatedAt, &o.UpdatedAt, &o.Custom)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, ErrNotFound
	}
	o.Owner = person(uID, uName, uPic)
	return o, err
}

func (s *PgStore) Organizations(ctx context.Context, companyID string, f ListFilter) ([]Organization, error) {
	var w setList
	where := "o.company_id = " + w.arg(companyID) + " AND o.deleted_at IS NULL"
	if f.Query != "" {
		where += " AND o.search_text LIKE '%' || crm_norm(" + w.arg(searchTerm(f.Query)) + ") || '%'"
	}
	if f.OwnerID != "" {
		where += " AND o.owner_id = " + w.arg(f.OwnerID)
	}
	rows, err := s.db.Query(ctx, orgSelect+" WHERE "+where+" ORDER BY o.updated_at DESC, o.id LIMIT "+w.arg(f.Limit)+" OFFSET "+w.arg(f.Offset), w.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Organization, error) { return scanOrg(r) })
}

func (s *PgStore) Organization(ctx context.Context, companyID, id string) (Organization, error) {
	return getOrg(ctx, s.db, companyID, id)
}

func getOrg(ctx context.Context, q querier, companyID, id string) (Organization, error) {
	return scanOrg(q.QueryRow(ctx, orgSelect+` WHERE o.company_id = $1 AND o.id = $2 AND o.deleted_at IS NULL`, companyID, id))
}

// orgColumns maps OrganizationFields to columns, in a fixed order.
func orgColumns(f *OrganizationFields) []struct {
	col, key string
	v        *string
} {
	return []struct {
		col, key string
		v        *string
	}{
		{"name", "name", f.Name}, {"legal_name", "legalName", f.LegalName}, {"cnpj", "cnpj", f.CNPJ},
		{"email", "email", f.Email}, {"phone", "phone", f.Phone}, {"website", "website", f.Website},
		{"segment", "segment", f.Segment}, {"address", "address", f.Address}, {"city", "city", f.City},
		{"state", "state", f.State}, {"owner_id", "owner", f.OwnerID},
	}
}

func insertOrganization(ctx context.Context, q querier, companyID string, a Actor, f OrganizationFields) (string, error) {
	if f.OwnerID != nil && *f.OwnerID != "" {
		if err := belongs(ctx, q, "users", companyID, *f.OwnerID); err != nil {
			return "", err
		}
	}
	var set setList
	cols, vals := []string{"company_id", "created_by"}, []string{set.arg(companyID), set.arg(nz(&a.UserID))}
	if len(f.Custom) > 0 {
		cols = append(cols, "custom")
		vals = append(vals, "jsonb_strip_nulls("+set.arg(f.Custom)+"::jsonb)")
	}
	for _, c := range orgColumns(&f) {
		if c.v == nil || *c.v == "" {
			continue
		}
		cols = append(cols, c.col)
		vals = append(vals, set.arg(*c.v))
	}
	var id string
	if err := q.QueryRow(ctx, `INSERT INTO crm_organizations (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(vals, ", ")+`) RETURNING id::text`,
		set.args...).Scan(&id); err != nil {
		return "", err
	}
	return id, emit(ctx, q, companyID, a, "organization", id, "organization.created", map[string]any{"target": str(f.Name)})
}

func (s *PgStore) CreateOrganization(ctx context.Context, companyID string, a Actor, f OrganizationFields) (Organization, error) {
	var out Organization
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		id, err := insertOrganization(ctx, tx, companyID, a, f)
		if err != nil {
			return err
		}
		out, err = getOrg(ctx, tx, companyID, id)
		return err
	})
	if uniqueViolation(err, "crm_organizations_cnpj_uidx") {
		return Organization{}, ErrDuplicateCNPJ
	}
	return out, err
}

func (s *PgStore) UpdateOrganization(ctx context.Context, companyID string, a Actor, id string, f OrganizationFields) (Organization, error) {
	var out Organization
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if f.OwnerID != nil && *f.OwnerID != "" {
			if err := belongs(ctx, tx, "users", companyID, *f.OwnerID); err != nil {
				return err
			}
		}
		var set setList
		fields := []string{}
		for _, c := range orgColumns(&f) {
			if c.v == nil {
				continue
			}
			if c.col == "name" {
				set.add(c.col, *c.v)
			} else {
				set.add(c.col, nz(c.v))
			}
			fields = append(fields, c.key)
		}
		if len(f.Custom) > 0 {
			set.sets = append(set.sets, "custom = jsonb_strip_nulls(custom || "+set.arg(f.Custom)+"::jsonb)")
			fields = append(fields, "custom")
		}
		if len(fields) == 0 {
			return ErrNothingChanged
		}
		set.sets = append(set.sets, "filled_by = filled_by - "+set.arg(fields)+"::text[]", "updated_at = now()")
		tag, err := tx.Exec(ctx, `UPDATE crm_organizations SET `+strings.Join(set.sets, ", ")+
			` WHERE company_id = `+set.arg(companyID)+` AND id = `+set.arg(id)+` AND deleted_at IS NULL`, set.args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if out, err = getOrg(ctx, tx, companyID, id); err != nil {
			return err
		}
		return emit(ctx, tx, companyID, a, "organization", id, "organization.updated", map[string]any{"target": out.Name, "fields": fields})
	})
	if uniqueViolation(err, "crm_organizations_cnpj_uidx") {
		return Organization{}, ErrDuplicateCNPJ
	}
	return out, err
}

func (s *PgStore) SetOrganizationDeleted(ctx context.Context, companyID string, a Actor, id string, deleted bool) error {
	return setDeleted(ctx, s.db, "crm_organizations", "organization", companyID, a, id, deleted)
}

// FillOrganization writes the values an integration found into the fields
// that are still empty, never over what a person typed, and remembers which
// integration filled each one. It returns the fields it filled.
func (s *PgStore) FillOrganization(ctx context.Context, companyID string, a Actor, id string, f OrganizationFields) ([]string, error) {
	var filled []string
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		cur, err := scanOrg(tx.QueryRow(ctx, orgSelect+` WHERE o.company_id = $1 AND o.id = $2 AND o.deleted_at IS NULL FOR UPDATE OF o`, companyID, id))
		if err != nil {
			return err
		}
		current := map[string]string{
			"legalName": cur.LegalName, "email": cur.Email, "phone": cur.Phone, "website": cur.Website,
			"segment": cur.Segment, "address": cur.Address, "city": cur.City, "state": cur.State,
		}
		var set setList
		by := map[string]string{}
		for _, c := range orgColumns(&f) {
			// The name, CNPJ and owner are the person's choice; never auto-filled.
			if c.v == nil || *c.v == "" || c.key == "name" || c.key == "cnpj" || c.key == "owner" || current[c.key] != "" {
				continue
			}
			set.add(c.col, *c.v)
			by[c.key] = a.Integration
			filled = append(filled, c.key)
		}
		if len(filled) == 0 {
			_, err := tx.Exec(ctx, `UPDATE crm_organizations SET enriched_at = now() WHERE id = $1`, id)
			return err
		}
		set.sets = append(set.sets, "filled_by = filled_by || "+set.arg(by)+"::jsonb", "enriched_at = now()", "updated_at = now()")
		if _, err := tx.Exec(ctx, `UPDATE crm_organizations SET `+strings.Join(set.sets, ", ")+` WHERE id = `+set.arg(id), set.args...); err != nil {
			return err
		}
		return emit(ctx, tx, companyID, a, "organization", id, "organization.enriched", map[string]any{"target": cur.Name, "fields": filled})
	})
	return filled, err
}

/* ── Histórico e anotações ──────────────────────────────────────────────── */

func (s *PgStore) Events(ctx context.Context, companyID, entityType, entityID string) ([]Event, error) {
	rows, err := s.db.Query(ctx, `
		SELECT e.id, e.type, e.actor_kind, coalesce(e.actor_name, u.name, ''), e.data, e.created_at
		FROM crm_events e LEFT JOIN users u ON u.id = e.actor_id
		WHERE e.company_id = $1 AND e.entity_type = $2 AND e.entity_id = $3
		ORDER BY e.id DESC LIMIT 200`, companyID, entityType, entityID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Event, error) {
		var e Event
		return e, r.Scan(&e.ID, &e.Type, &e.ActorKind, &e.ActorName, &e.Data, &e.CreatedAt)
	})
}

var noteColumn = map[string]string{"deal": "deal_id", "contact": "contact_id", "organization": "organization_id"}

func (s *PgStore) Notes(ctx context.Context, companyID, entityType, entityID string) ([]Note, error) {
	col, ok := noteColumn[entityType]
	if !ok {
		return nil, ErrNotFound
	}
	rows, err := s.db.Query(ctx, `
		SELECT n.id::text, n.body, coalesce(n.author_id::text, ''), coalesce(u.name, ''), n.source, n.created_at
		FROM crm_notes n LEFT JOIN users u ON u.id = n.author_id
		WHERE n.company_id = $1 AND n.`+col+` = $2 AND n.deleted_at IS NULL
		ORDER BY n.created_at DESC LIMIT 200`, companyID, entityID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Note, error) {
		var n Note
		return n, r.Scan(&n.ID, &n.Body, &n.AuthorID, &n.Author, &n.Source, &n.CreatedAt)
	})
}

func (s *PgStore) AddNote(ctx context.Context, companyID string, a Actor, entityType, entityID, body string) (Note, error) {
	col, ok := noteColumn[entityType]
	if !ok {
		return Note{}, ErrNotFound
	}
	source := "manual"
	if a.Integration != "" {
		source = a.Integration
	}
	var n Note
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO crm_notes (company_id, `+col+`, body, author_id, source)
			VALUES ($1, $2, $3, $4, $5) RETURNING id::text, body, source, created_at`,
			companyID, entityID, body, nz(&a.UserID), source).Scan(&n.ID, &n.Body, &n.Source, &n.CreatedAt)
		if err != nil {
			return err
		}
		n.Author = a.Name
		n.AuthorID = a.UserID
		preview := []rune(body)
		if len(preview) > 140 {
			preview = append(preview[:140], '…')
		}
		return emit(ctx, tx, companyID, a, entityType, entityID, "note.created", map[string]any{"noteId": n.ID, "preview": string(preview)})
	})
	return n, err
}

/* ── Home ───────────────────────────────────────────────────────────────── */

var brt = time.FixedZone("BRT", -3*3600) // Brazil has had no DST since 2019

func (s *PgStore) Home(ctx context.Context, companyID, ownerID, userID string, from, to time.Time, buckets int) (HomeData, bool, error) {
	d := HomeData{
		Created: make([]int64, buckets), Won: make([]int64, buckets), Lost: make([]int64, buckets),
		WonCount: make([]int, buckets), LostCount: make([]int, buckets),
		Funnel: []FunnelStage{}, Agenda: []AgendaItem{}, Activity: []ActivityItem{},
	}
	var has bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_deals WHERE company_id = $1 AND deleted_at IS NULL
		AND ($2 = '' OR owner_id::text = $2))`, companyID, ownerID).Scan(&has); err != nil || !has {
		return d, false, err
	}
	const scope = ` company_id = $1 AND deleted_at IS NULL AND ($2 = '' OR owner_id::text = $2) `
	if err := s.db.QueryRow(ctx, `SELECT count(*), coalesce(sum(value_cents), 0) FROM crm_deals WHERE`+scope+`AND status = 'open'`,
		companyID, ownerID).Scan(&d.OpenCount, &d.OpenValueCents); err != nil {
		return d, false, err
	}

	// Series: per time bucket, value created and deals won / lost.
	bucket := func(col string) string {
		return `least(width_bucket(extract(epoch FROM ` + col + `), extract(epoch FROM $3::timestamptz), extract(epoch FROM $4::timestamptz), $5), $5)`
	}
	rows, err := s.db.Query(ctx, `
		SELECT 'created', `+bucket("created_at")+`, count(*), coalesce(sum(value_cents), 0) FROM crm_deals
		WHERE`+scope+`AND created_at >= $3 AND created_at <= $4 GROUP BY 2
		UNION ALL
		SELECT status, `+bucket("closed_at")+`, count(*), coalesce(sum(value_cents), 0) FROM crm_deals
		WHERE`+scope+`AND status <> 'open' AND closed_at >= $3 AND closed_at <= $4 GROUP BY 1, 2`,
		companyID, ownerID, from, to, buckets)
	if err != nil {
		return d, false, err
	}
	for rows.Next() {
		var kind string
		var b, n int
		var v int64
		if err := rows.Scan(&kind, &b, &n, &v); err != nil {
			rows.Close()
			return d, false, err
		}
		if b < 1 {
			continue
		}
		switch kind {
		case "created":
			d.Created[b-1] += v
		case "won":
			d.Won[b-1] += v
			d.WonCount[b-1] += n
		case "lost":
			d.Lost[b-1] += v
			d.LostCount[b-1] += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return d, false, err
	}

	// Funnel of the first funil: how many negotiations of the period reached each stage.
	stages, err := s.db.Query(ctx, `
		SELECT s.id::text, s.name FROM crm_stages s
		WHERE s.pipeline_id = (SELECT id FROM crm_pipelines WHERE company_id = $1 ORDER BY position, created_at LIMIT 1)
		ORDER BY s.position, s.created_at`, companyID)
	if err != nil {
		return d, false, err
	}
	type st struct{ id, name string }
	list, err := pgx.CollectRows(stages, func(r pgx.CollectableRow) (st, error) {
		var x st
		return x, r.Scan(&x.id, &x.name)
	})
	if err != nil {
		return d, false, err
	}
	if len(list) > 0 {
		idx := map[string]int{}
		for i, x := range list {
			idx[x.id] = i
		}
		counts := make([]int, len(list)+1)
		values := make([]int64, len(list)+1)
		rows, err := s.db.Query(ctx, `SELECT stage_id::text, status, value_cents FROM crm_deals
			WHERE`+scope+`AND pipeline_id = (SELECT pipeline_id FROM crm_stages WHERE id = $3) AND created_at >= $4`,
			companyID, ownerID, list[0].id, from)
		if err != nil {
			return d, false, err
		}
		for rows.Next() {
			var sid, status string
			var v int64
			if err := rows.Scan(&sid, &status, &v); err != nil {
				rows.Close()
				return d, false, err
			}
			reached := idx[sid]
			if status == "won" {
				reached = len(list)
			}
			for i := 0; i <= reached; i++ {
				counts[i]++
				values[i] += v
			}
		}
		rows.Close()
		for i, x := range list {
			d.Funnel = append(d.Funnel, FunnelStage{Stage: x.name, Count: counts[i], Value: float64(values[i]) / 100})
		}
		d.Funnel = append(d.Funnel, FunnelStage{Stage: "Vendas", Count: counts[len(list)], Value: float64(values[len(list)]) / 100})
	}

	// Today's agenda: the user's open tasks due today (Brasília time).
	now := time.Now().In(brt)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, brt)
	trows, err := s.db.Query(ctx, `
		SELECT t.id::text, t.due_at, coalesce(t.duration_min, 30), t.title, coalesce(c.name, o.name, ''), t.kind
		FROM crm_tasks t
		LEFT JOIN crm_contacts c ON c.id = t.contact_id
		LEFT JOIN crm_organizations o ON o.id = t.organization_id
		WHERE t.company_id = $1 AND t.owner_id = $2 AND t.done_at IS NULL AND t.deleted_at IS NULL
		  AND t.due_at >= $3 AND t.due_at < $4
		ORDER BY t.due_at LIMIT 20`, companyID, userID, dayStart, dayStart.Add(24*time.Hour))
	if err != nil {
		return d, false, err
	}
	for trows.Next() {
		var a AgendaItem
		var at time.Time
		var kind string
		if err := trows.Scan(&a.ID, &at, &a.DurationMin, &a.Title, &a.Who, &kind); err != nil {
			trows.Close()
			return d, false, err
		}
		a.At = at.Format(time.RFC3339)
		switch kind {
		case "call", "whatsapp":
			a.Kind = "call"
		default:
			a.Kind = "meeting"
		}
		d.Agenda = append(d.Agenda, a)
	}
	trows.Close()

	// Recent activity.
	arows, err := s.db.Query(ctx, `
		SELECT e.id, coalesce(e.actor_name, u.name, 'Sistema'), e.type, coalesce(e.data->>'target', ''), e.created_at
		FROM crm_events e LEFT JOIN users u ON u.id = e.actor_id
		WHERE e.company_id = $1 AND ($2 = '' OR e.actor_id::text = $2) AND e.type NOT IN ('deal.updated', 'contact.updated', 'organization.updated')
		ORDER BY e.id DESC LIMIT 8`, companyID, ownerID)
	if err != nil {
		return d, false, err
	}
	for arows.Next() {
		var id int64
		var who, typ, target string
		var at time.Time
		if err := arows.Scan(&id, &who, &typ, &target, &at); err != nil {
			arows.Close()
			return d, false, err
		}
		d.Activity = append(d.Activity, ActivityItem{ID: fmt.Sprint("crm-", id), Who: who, What: eventPhrase(typ), Target: target, At: at.Format(time.RFC3339)})
	}
	arows.Close()
	return d, true, nil
}

// customJSON: a nil map is stored as {}.
func customJSON(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
