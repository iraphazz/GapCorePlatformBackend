package crm

// Configurações do CRM: funis e etapas, fontes, motivos de perda e campos
// personalizados. Only admins and managers change them; everyone reads them
// through the bootstrap.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

var (
	ErrInUse      = errors.New("still in use")
	ErrLastOne    = errors.New("cannot remove the last one")
	ErrNoDatabase = errors.New("crm: feature needs the Postgres store")
)

// CustomField is the definition of an extra field of deals, contacts or companies.
type CustomField struct {
	ID       string   `json:"id"`
	Entity   string   `json:"entity"` // deal | contact | organization
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Type     string   `json:"type"` // text | long_text | number | money | date | select | boolean
	Options  []string `json:"options"`
	Position int      `json:"position"`
}

var fieldTypes = map[string]bool{"text": true, "long_text": true, "number": true, "money": true, "date": true, "select": true, "boolean": true}

/* ── Store ──────────────────────────────────────────────────────────────── */

func (s *PgStore) CustomFields(ctx context.Context, companyID, entity string) ([]CustomField, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text, entity, key, label, type, options, position FROM crm_custom_fields
		WHERE company_id = $1 AND archived_at IS NULL AND ($2 = '' OR entity = $2)
		ORDER BY entity, position, created_at`, companyID, entity)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CustomField, error) {
		var f CustomField
		return f, r.Scan(&f.ID, &f.Entity, &f.Key, &f.Label, &f.Type, &f.Options, &f.Position)
	})
}

func (s *PgStore) CreateCustomField(ctx context.Context, companyID string, f CustomField) (CustomField, error) {
	// A key archived before comes back to life with the new definition.
	err := s.db.QueryRow(ctx, `
		INSERT INTO crm_custom_fields (company_id, entity, key, label, type, options, position)
		VALUES ($1, $2, $3, $4, $5, $6, (SELECT coalesce(max(position), -1) + 1 FROM crm_custom_fields WHERE company_id = $1 AND entity = $2))
		ON CONFLICT (company_id, entity, key) DO UPDATE SET label = EXCLUDED.label, type = EXCLUDED.type,
			options = EXCLUDED.options, archived_at = NULL
			WHERE crm_custom_fields.archived_at IS NOT NULL
		RETURNING id::text, position`, companyID, f.Entity, f.Key, f.Label, f.Type, f.Options).Scan(&f.ID, &f.Position)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, &FieldError{"label", "Já existe um campo com esse nome."}
	}
	return f, err
}

func (s *PgStore) UpdateCustomField(ctx context.Context, companyID, id string, label *string, options []string, position *int) (CustomField, error) {
	var f CustomField
	err := s.db.QueryRow(ctx, `UPDATE crm_custom_fields SET label = coalesce($3, label), options = coalesce($4, options),
		position = coalesce($5, position)
		WHERE company_id = $1 AND id = $2 AND archived_at IS NULL
		RETURNING id::text, entity, key, label, type, options, position`, companyID, id, label, options, position).
		Scan(&f.ID, &f.Entity, &f.Key, &f.Label, &f.Type, &f.Options, &f.Position)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

func (s *PgStore) ArchiveCustomField(ctx context.Context, companyID, id string) error {
	tag, err := s.db.Exec(ctx, `UPDATE crm_custom_fields SET archived_at = now() WHERE company_id = $1 AND id = $2 AND archived_at IS NULL`, companyID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// CreatePipeline makes a funil with its etapas.
func (s *PgStore) CreatePipeline(ctx context.Context, companyID, name string, stages []string) (string, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO crm_pipelines (company_id, name, position)
			VALUES ($1, $2, (SELECT coalesce(max(position), -1) + 1 FROM crm_pipelines WHERE company_id = $1)) RETURNING id::text`,
			companyID, name).Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO crm_stages (company_id, pipeline_id, name, position)
			SELECT $1, $2, name, ord - 1 FROM unnest($3::text[]) WITH ORDINALITY AS t(name, ord)`, companyID, id, stages)
		return err
	})
	return id, err
}

func (s *PgStore) RenamePipeline(ctx context.Context, companyID, id, name string) error {
	tag, err := s.db.Exec(ctx, `UPDATE crm_pipelines SET name = $3, updated_at = now() WHERE company_id = $1 AND id = $2`, companyID, id, name)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// DeletePipeline removes an empty funil (deals in the trash go with it).
func (s *PgStore) DeletePipeline(ctx context.Context, companyID, id string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var total, live int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM crm_pipelines WHERE company_id = $1),
			(SELECT count(*) FROM crm_deals WHERE pipeline_id = $2 AND company_id = $1 AND deleted_at IS NULL)`, companyID, id).Scan(&total, &live); err != nil {
			return err
		}
		if total <= 1 {
			return ErrLastOne
		}
		if live > 0 {
			return ErrInUse
		}
		if _, err := tx.Exec(ctx, `DELETE FROM crm_deals WHERE pipeline_id = $1 AND company_id = $2 AND deleted_at IS NOT NULL`, id, companyID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM crm_pipelines WHERE company_id = $1 AND id = $2`, companyID, id)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}

// Reorder sets position = index for the given ids of a table (scoped by company,
// and by pipeline for stages).
func (s *PgStore) Reorder(ctx context.Context, table, companyID, pipelineID string, ids []string) error {
	switch table {
	case "crm_pipelines", "crm_stages", "crm_sources", "crm_loss_reasons", "crm_custom_fields":
	default:
		return fmt.Errorf("reorder: unknown table %s", table)
	}
	extra := ""
	args := []any{companyID, ids}
	if table == "crm_stages" {
		extra = " AND t.pipeline_id = $3"
		args = append(args, pipelineID)
	}
	_, err := s.db.Exec(ctx, `UPDATE `+table+` t SET position = o.ord - 1
		FROM unnest($2::uuid[]) WITH ORDINALITY AS o(id, ord)
		WHERE t.id = o.id AND t.company_id = $1`+extra, args...)
	return err
}

func (s *PgStore) CreateStage(ctx context.Context, companyID, pipelineID, name string) (string, error) {
	var id string
	err := s.db.QueryRow(ctx, `INSERT INTO crm_stages (company_id, pipeline_id, name, position)
		SELECT $1, p.id, $3, (SELECT coalesce(max(position), -1) + 1 FROM crm_stages WHERE pipeline_id = p.id)
		FROM crm_pipelines p WHERE p.id = $2 AND p.company_id = $1 RETURNING id::text`, companyID, pipelineID, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

func (s *PgStore) RenameStage(ctx context.Context, companyID, id, name string) error {
	tag, err := s.db.Exec(ctx, `UPDATE crm_stages SET name = $3 WHERE company_id = $1 AND id = $2`, companyID, id, name)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// DeleteStage moves every deal of the stage (open, closed or trashed) to
// moveTo, a stage of the same funil, then removes it.
func (s *PgStore) DeleteStage(ctx context.Context, companyID string, a Actor, id, moveTo string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var pid string
		var count int
		err := tx.QueryRow(ctx, `SELECT pipeline_id::text, (SELECT count(*) FROM crm_stages x WHERE x.pipeline_id = s.pipeline_id)
			FROM crm_stages s WHERE s.company_id = $1 AND s.id = $2`, companyID, id).Scan(&pid, &count)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if count <= 1 {
			return ErrLastOne
		}
		var deals int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM crm_deals WHERE stage_id = $1`, id).Scan(&deals); err != nil {
			return err
		}
		if deals > 0 {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_stages WHERE id = $1 AND pipeline_id = $2 AND id <> $3)`,
				nullID(moveTo), pid, id).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return ErrInUse
			}
			if _, err := tx.Exec(ctx, `UPDATE crm_deals SET stage_id = $2, stage_changed_at = now(), updated_at = now() WHERE stage_id = $1`, id, moveTo); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `DELETE FROM crm_stages WHERE id = $1`, id)
		return err
	})
}

// nullID turns "" into NULL so a uuid comparison doesn't fail.
func nullID(id string) any {
	if !IsID(id) {
		return nil
	}
	return id
}

var listTables = map[string]string{"sources": "crm_sources", "loss-reasons": "crm_loss_reasons"}

func (s *PgStore) AddListItem(ctx context.Context, companyID, table, name string) (Ref, error) {
	r := Ref{Name: name}
	err := s.db.QueryRow(ctx, `INSERT INTO `+table+` (company_id, name, position)
		VALUES ($1, $2, (SELECT coalesce(max(position), -1) + 1 FROM `+table+` WHERE company_id = $1)) RETURNING id::text`,
		companyID, name).Scan(&r.ID)
	return r, err
}

func (s *PgStore) RenameListItem(ctx context.Context, companyID, table, id, name string) error {
	tag, err := s.db.Exec(ctx, `UPDATE `+table+` SET name = $3 WHERE company_id = $1 AND id = $2 AND archived_at IS NULL`, companyID, id, name)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// ArchiveListItem hides a fonte / motivo; deals that used it keep showing it.
func (s *PgStore) ArchiveListItem(ctx context.Context, companyID, table, id string) error {
	tag, err := s.db.Exec(ctx, `UPDATE `+table+` SET archived_at = now() WHERE company_id = $1 AND id = $2 AND archived_at IS NULL`, companyID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

/* ── Service ────────────────────────────────────────────────────────────── */

func (s *Service) pgStore() (*PgStore, error) {
	if s.pg == nil {
		return nil, ErrNoDatabase
	}
	return s.pg, nil
}

func cleanName(v string, max int, field, what string) (string, error) {
	v = collapse(v)
	if v == "" {
		return "", &FieldError{field, "Digite " + what + "."}
	}
	if utf8.RuneCountInString(v) > max {
		return "", &FieldError{field, fmt.Sprintf("Use até %d caracteres.", max)}
	}
	return v, nil
}

func (s *Service) CustomFields(ctx context.Context, u auth.User) ([]CustomField, error) {
	pg, err := s.pgStore()
	if err != nil {
		return nil, err
	}
	return pg.CustomFields(ctx, u.CompanyID, "")
}

var keyClean = regexp.MustCompile(`[^a-z0-9]+`)

// fieldKey: "Data de aniversário" → "data_de_aniversario".
func fieldKey(label string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(label) {
		b.WriteRune(unaccent(r))
	}
	k := strings.Trim(keyClean.ReplaceAllString(b.String(), "_"), "_")
	if k == "" || k[0] < 'a' || k[0] > 'z' {
		k = "campo_" + k
	}
	if len(k) > 40 {
		k = strings.TrimRight(k[:40], "_")
	}
	return k
}

func cleanOptions(opts []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, o := range opts {
		o = collapse(o)
		if o == "" || seen[strings.ToLower(o)] {
			continue
		}
		if utf8.RuneCountInString(o) > 80 {
			return nil, &FieldError{"options", "Cada opção pode ter até 80 caracteres."}
		}
		seen[strings.ToLower(o)] = true
		out = append(out, o)
	}
	if len(out) > 100 {
		return nil, &FieldError{"options", "Use até 100 opções."}
	}
	return out, nil
}

func (s *Service) CreateCustomField(ctx context.Context, u auth.User, f CustomField) (CustomField, error) {
	if err := canConfigure(u); err != nil {
		return f, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return f, err
	}
	if f.Entity != "deal" && f.Entity != "contact" && f.Entity != "organization" {
		return f, &FieldError{"entity", "Escolha onde o campo aparece."}
	}
	if !fieldTypes[f.Type] {
		return f, &FieldError{"type", "Escolha o tipo do campo."}
	}
	if f.Label, err = cleanName(f.Label, 60, "label", "o nome do campo"); err != nil {
		return f, err
	}
	if f.Options, err = cleanOptions(f.Options); err != nil {
		return f, err
	}
	if f.Type == "select" && len(f.Options) == 0 {
		return f, &FieldError{"options", "Coloque ao menos uma opção."}
	}
	if f.Type != "select" {
		f.Options = []string{}
	}
	f.Key = fieldKey(f.Label)
	return pg.CreateCustomField(ctx, u.CompanyID, f)
}

type CustomFieldChange struct {
	Label    *string  `json:"label"`
	Options  []string `json:"options"`
	Position *int     `json:"position"`
}

func (s *Service) UpdateCustomField(ctx context.Context, u auth.User, id string, c CustomFieldChange) (CustomField, error) {
	if err := canConfigure(u); err != nil {
		return CustomField{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return CustomField{}, err
	}
	if c.Label != nil {
		v, err := cleanName(*c.Label, 60, "label", "o nome do campo")
		if err != nil {
			return CustomField{}, err
		}
		c.Label = &v
	}
	if c.Options != nil {
		if c.Options, err = cleanOptions(c.Options); err != nil {
			return CustomField{}, err
		}
	}
	return pg.UpdateCustomField(ctx, u.CompanyID, id, c.Label, c.Options, c.Position)
}

func (s *Service) DeleteCustomField(ctx context.Context, u auth.User, id string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	return pg.ArchiveCustomField(ctx, u.CompanyID, id)
}

// cleanCustom validates custom values against the company's definitions:
// unknown keys are refused, values are converted to their type, and a null
// (or empty text) removes the value.
func (s *Service) cleanCustom(ctx context.Context, companyID, entity string, in map[string]any) (map[string]any, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if s.pg == nil {
		return nil, nil
	}
	defs, err := s.pg.CustomFields(ctx, companyID, entity)
	if err != nil {
		return nil, err
	}
	byKey := map[string]CustomField{}
	for _, d := range defs {
		byKey[d.Key] = d
	}
	out := map[string]any{}
	for k, v := range in {
		d, ok := byKey[k]
		if !ok {
			return nil, &FieldError{"custom." + k, "Esse campo não existe mais. Atualize a página."}
		}
		bad := &FieldError{"custom." + k, "Confira o campo “" + d.Label + "”."}
		if v == nil {
			out[k] = nil
			continue
		}
		if sv, ok := v.(string); ok && strings.TrimSpace(sv) == "" {
			out[k] = nil
			continue
		}
		switch d.Type {
		case "text", "long_text":
			sv, ok := v.(string)
			max := 300
			if d.Type == "long_text" {
				max = 5000
			}
			if !ok || utf8.RuneCountInString(sv) > max {
				return nil, bad
			}
			out[k] = strings.TrimSpace(sv)
		case "number", "money":
			n, ok := v.(float64)
			if !ok || math.IsNaN(n) || math.IsInf(n, 0) || math.Abs(n) > 1e15 {
				return nil, bad
			}
			if d.Type == "money" {
				n = math.Round(n) // cents
			}
			out[k] = n
		case "date":
			sv, ok := v.(string)
			if !ok || !validDate(sv) {
				return nil, bad
			}
			out[k] = sv
		case "select":
			sv, ok := v.(string)
			found := false
			for _, o := range d.Options {
				found = found || o == sv
			}
			if !ok || !found {
				return nil, bad
			}
			out[k] = sv
		case "boolean":
			b, ok := v.(bool)
			if !ok {
				return nil, bad
			}
			out[k] = b
		}
	}
	return out, nil
}

/* ── Funis, etapas e listas ─────────────────────────────────────────────── */

func (s *Service) CreatePipeline(ctx context.Context, u auth.User, name string, stages []string) (Pipeline, error) {
	if err := canConfigure(u); err != nil {
		return Pipeline{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return Pipeline{}, err
	}
	if name, err = cleanName(name, 80, "name", "o nome do funil"); err != nil {
		return Pipeline{}, err
	}
	clean := []string{}
	for _, st := range stages {
		if v, err := cleanName(st, 60, "stages", "o nome da etapa"); err == nil {
			clean = append(clean, v)
		}
	}
	if len(clean) == 0 {
		clean = defaultStages
	}
	if len(clean) > 30 {
		return Pipeline{}, &FieldError{"stages", "Use até 30 etapas."}
	}
	id, err := pg.CreatePipeline(ctx, u.CompanyID, name, clean)
	if err != nil {
		return Pipeline{}, err
	}
	return s.pipeline(ctx, u.CompanyID, id)
}

func (s *Service) pipeline(ctx context.Context, companyID, id string) (Pipeline, error) {
	list, err := s.store.Pipelines(ctx, companyID)
	if err != nil {
		return Pipeline{}, err
	}
	for _, p := range list {
		if p.ID == id {
			return p, nil
		}
	}
	return Pipeline{}, ErrNotFound
}

func (s *Service) RenamePipeline(ctx context.Context, u auth.User, id, name string) (Pipeline, error) {
	if err := canConfigure(u); err != nil {
		return Pipeline{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return Pipeline{}, err
	}
	if name, err = cleanName(name, 80, "name", "o nome do funil"); err != nil {
		return Pipeline{}, err
	}
	if err := pg.RenamePipeline(ctx, u.CompanyID, id, name); err != nil {
		return Pipeline{}, err
	}
	return s.pipeline(ctx, u.CompanyID, id)
}

func (s *Service) DeletePipeline(ctx context.Context, u auth.User, id string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	return pg.DeletePipeline(ctx, u.CompanyID, id)
}

func checkIDs(ids []string) error {
	if len(ids) == 0 || len(ids) > 200 {
		return ErrInvalidRef
	}
	for _, id := range ids {
		if !IsID(id) {
			return ErrInvalidRef
		}
	}
	return nil
}

func (s *Service) Reorder(ctx context.Context, u auth.User, what, pipelineID string, ids []string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	if err := checkIDs(ids); err != nil {
		return err
	}
	table := map[string]string{"pipelines": "crm_pipelines", "stages": "crm_stages", "sources": "crm_sources",
		"loss-reasons": "crm_loss_reasons", "fields": "crm_custom_fields"}[what]
	if table == "" || (what == "stages" && !IsID(pipelineID)) {
		return ErrNotFound
	}
	return pg.Reorder(ctx, table, u.CompanyID, pipelineID, ids)
}

func (s *Service) CreateStage(ctx context.Context, u auth.User, pipelineID, name string) (Pipeline, error) {
	if err := canConfigure(u); err != nil {
		return Pipeline{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return Pipeline{}, err
	}
	if name, err = cleanName(name, 60, "name", "o nome da etapa"); err != nil {
		return Pipeline{}, err
	}
	if _, err := pg.CreateStage(ctx, u.CompanyID, pipelineID, name); err != nil {
		return Pipeline{}, err
	}
	return s.pipeline(ctx, u.CompanyID, pipelineID)
}

func (s *Service) RenameStage(ctx context.Context, u auth.User, id, name string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	if name, err = cleanName(name, 60, "name", "o nome da etapa"); err != nil {
		return err
	}
	return pg.RenameStage(ctx, u.CompanyID, id, name)
}

func (s *Service) DeleteStage(ctx context.Context, u auth.User, id, moveTo string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	return pg.DeleteStage(ctx, u.CompanyID, actorOf(u), id, moveTo)
}

func (s *Service) AddListItem(ctx context.Context, u auth.User, list, name string) (Ref, error) {
	if err := canConfigure(u); err != nil {
		return Ref{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return Ref{}, err
	}
	table := listTables[list]
	if table == "" {
		return Ref{}, ErrNotFound
	}
	if name, err = cleanName(name, 60, "name", "o nome"); err != nil {
		return Ref{}, err
	}
	return pg.AddListItem(ctx, u.CompanyID, table, name)
}

func (s *Service) RenameListItem(ctx context.Context, u auth.User, list, id, name string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	table := listTables[list]
	if table == "" {
		return ErrNotFound
	}
	if name, err = cleanName(name, 60, "name", "o nome"); err != nil {
		return err
	}
	return pg.RenameListItem(ctx, u.CompanyID, table, id, name)
}

func (s *Service) ArchiveListItem(ctx context.Context, u auth.User, list, id string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	table := listTables[list]
	if table == "" {
		return ErrNotFound
	}
	return pg.ArchiveListItem(ctx, u.CompanyID, table, id)
}
