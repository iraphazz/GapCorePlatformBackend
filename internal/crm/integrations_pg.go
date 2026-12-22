package crm

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const integrationCols = `id::text, company_id::text, kind, name, status, config, coalesce(token_hint, ''), coalesce(signing_secret, ''),
	received, sent, failures, last_event_at, coalesce(last_error, ''), last_sample, cursor, coalesce(created_by::text, ''), created_at`

func scanIntegration(row pgx.Row) (Integration, error) {
	var in Integration
	err := row.Scan(&in.ID, &in.CompanyID, &in.Kind, &in.Name, &in.Status, &in.Config, &in.TokenHint, &in.SigningSecret,
		&in.Received, &in.Sent, &in.Failures, &in.LastEventAt, &in.LastError, &in.LastSample, &in.Cursor, &in.CreatedBy, &in.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return in, ErrNotFound
	}
	if in.Config == nil {
		in.Config = map[string]any{}
	}
	return in, err
}

func (s *PgStore) Integrations(ctx context.Context, companyID string) ([]Integration, error) {
	rows, err := s.db.Query(ctx, `SELECT `+integrationCols+` FROM crm_integrations
		WHERE company_id = $1 AND kind <> 'receita' ORDER BY created_at`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Integration, error) { return s.scanIntegration(r) })
}

func (s *PgStore) Integration(ctx context.Context, companyID, id string) (Integration, error) {
	return s.scanIntegration(s.db.QueryRow(ctx, `SELECT `+integrationCols+` FROM crm_integrations WHERE company_id = $1 AND id = $2`, companyID, id))
}

func (s *PgStore) IntegrationByToken(ctx context.Context, hash []byte) (Integration, error) {
	return s.scanIntegration(s.db.QueryRow(ctx, `SELECT `+integrationCols+` FROM crm_integrations i
		WHERE token_hash = $1 AND kind IN ('webhook_in', 'whatsapp', 'meta_leads', 'calendar', 'notes_in', 'email_in', 'site')
		  AND EXISTS (SELECT 1 FROM companies c WHERE c.id = i.company_id AND c.status = 'active')`, hash))
}

func (s *PgStore) CreateIntegration(ctx context.Context, companyID, userID string, in Integration, tokenHash []byte) (Integration, error) {
	return s.scanIntegration(s.db.QueryRow(ctx, `
		INSERT INTO crm_integrations (company_id, kind, name, status, config, token_hash, token_hint, signing_secret, cursor, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), nullif($8, ''), $9, nullif($10, '')::uuid)
		RETURNING `+integrationCols,
		companyID, in.Kind, in.Name, in.Status, s.sealConfig(in.Config), tokenHash, in.TokenHint, s.box.Seal(in.SigningSecret), in.Cursor, userID))
}

func (s *PgStore) UpdateIntegration(ctx context.Context, companyID, id string, name, status *string, config map[string]any) (Integration, error) {
	return s.scanIntegration(s.db.QueryRow(ctx, `
		UPDATE crm_integrations SET name = coalesce($3, name), status = coalesce($4, status),
		       config = coalesce($5, config),
		       -- resuming a failing delivery tries again right away
		       next_attempt_at = CASE WHEN $4 = 'active' THEN NULL ELSE next_attempt_at END,
		       updated_at = now()
		WHERE company_id = $1 AND id = $2 RETURNING `+integrationCols, companyID, id, name, status, s.sealConfig(config)))
}

func (s *PgStore) SetIntegrationToken(ctx context.Context, companyID, id string, hash []byte, hint string) error {
	tag, err := s.db.Exec(ctx, `UPDATE crm_integrations SET token_hash = $3, token_hint = $4, updated_at = now()
		WHERE company_id = $1 AND id = $2`, companyID, id, hash, hint)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *PgStore) DeleteIntegration(ctx context.Context, companyID, id string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM crm_integrations WHERE company_id = $1 AND id = $2 AND kind NOT IN ('receita', 'import')`, companyID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *PgStore) EnsureBuiltin(ctx context.Context, companyID, kind, name string) (Integration, error) {
	return s.scanIntegration(s.db.QueryRow(ctx, `
		INSERT INTO crm_integrations (company_id, kind, name) VALUES ($1, $2, $3)
		ON CONFLICT (company_id, kind) WHERE kind IN ('receita', 'import') DO UPDATE SET updated_at = crm_integrations.updated_at
		RETURNING `+integrationCols, companyID, kind, name))
}

func (s *PgStore) ReceitaEnabled(ctx context.Context, companyID string) (bool, error) {
	var status string
	err := s.db.QueryRow(ctx, `SELECT status FROM crm_integrations WHERE company_id = $1 AND kind = 'receita'`, companyID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil // on by default
	}
	return status == "active", err
}

func (s *PgStore) MaxEventID(ctx context.Context, companyID string) (int64, error) {
	var id int64
	err := s.db.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM crm_events WHERE company_id = $1`, companyID).Scan(&id)
	return id, err
}

func (s *PgStore) IntegrationLogs(ctx context.Context, companyID, id string, limit int) ([]IntegrationLog, error) {
	rows, err := s.db.Query(ctx, `SELECT id, direction, ok, summary, detail, created_at FROM crm_integration_logs
		WHERE company_id = $1 AND integration_id = $2 ORDER BY id DESC LIMIT $3`, companyID, id, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (IntegrationLog, error) {
		var l IntegrationLog
		return l, r.Scan(&l.ID, &l.Direction, &l.OK, &l.Summary, &l.Detail, &l.CreatedAt)
	})
}

func (s *PgStore) LogIntegration(ctx context.Context, l LogEntry) error {
	test := isTestHook(ctx)
	if test {
		l.Summary = "Teste: " + l.Summary
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO crm_integration_logs (company_id, integration_id, direction, ok, summary, detail)
			VALUES ($1, $2, $3, $4, $5, $6)`, l.CompanyID, l.IntegrationID, l.Direction, l.OK, l.Summary, l.Detail); err != nil {
			return err
		}
		if test {
			// A test is in the log, but the counters only show real traffic.
			return nil
		}
		var sample any
		if l.Sample != nil {
			sample = l.Sample
		}
		if _, err := tx.Exec(ctx, `UPDATE crm_integrations SET received = received + $2, sent = sent + $3, last_event_at = now(),
			last_error = CASE WHEN $4 THEN last_error ELSE $5 END, last_sample = coalesce($6, last_sample)
			WHERE id = $1`, l.IntegrationID, l.Received, l.Sent, l.OK, l.Summary, sample); err != nil {
			return err
		}
		// Keep the log short: the last 200 lines per connection.
		_, err := tx.Exec(ctx, `DELETE FROM crm_integration_logs WHERE integration_id = $1 AND id < (
			SELECT min(id) FROM (SELECT id FROM crm_integration_logs WHERE integration_id = $1 ORDER BY id DESC LIMIT 200) t)`, l.IntegrationID)
		return err
	})
}

/* ── Delivery ───────────────────────────────────────────────────────────── */

func (s *PgStore) DueWebhooks(ctx context.Context) ([]Integration, error) {
	rows, err := s.db.Query(ctx, `SELECT `+integrationCols+` FROM crm_integrations i
		WHERE kind = 'webhook_out' AND status = 'active' AND (next_attempt_at IS NULL OR next_attempt_at <= now())
		  AND EXISTS (SELECT 1 FROM crm_events e WHERE e.company_id = i.company_id AND e.id > i.cursor)
		LIMIT 100`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Integration, error) { return s.scanIntegration(r) })
}

func (s *PgStore) EventsAfter(ctx context.Context, companyID string, after int64, limit int) ([]OutEvent, error) {
	rows, err := s.db.Query(ctx, `
		SELECT e.id, e.type, e.entity_type, e.entity_id::text, e.actor_kind, coalesce(e.actor_name, u.name, ''), e.data, e.created_at
		FROM crm_events e LEFT JOIN users u ON u.id = e.actor_id
		WHERE e.company_id = $1 AND e.id > $2 ORDER BY e.id LIMIT $3`, companyID, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (OutEvent, error) {
		var e OutEvent
		return e, r.Scan(&e.ID, &e.Type, &e.EntityType, &e.EntityID, &e.ActorKind, &e.ActorName, &e.Data, &e.CreatedAt)
	})
}

// Delivered moves the cursor; ok also clears the failure state.
func (s *PgStore) Delivered(ctx context.Context, id string, cursor int64, sent int, ok bool) error {
	_, err := s.db.Exec(ctx, `UPDATE crm_integrations SET cursor = greatest(cursor, $2),
		failures = CASE WHEN $3 THEN 0 ELSE failures END,
		next_attempt_at = CASE WHEN $3 THEN NULL ELSE next_attempt_at END,
		last_error = CASE WHEN $3 THEN NULL ELSE last_error END
		WHERE id = $1`, id, cursor, ok)
	_ = sent
	return err
}

func (s *PgStore) DeliveryFailed(ctx context.Context, id, msg string, retryAt time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE crm_integrations SET failures = failures + 1, last_error = $2, next_attempt_at = $3 WHERE id = $1`, id, msg, retryAt)
	return err
}
