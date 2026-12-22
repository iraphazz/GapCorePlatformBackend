package crm

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
)

func (s *PgStore) InsertMessage(ctx context.Context, m MessageRow, a Actor) (string, bool, error) {
	var id string
	inserted := false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO crm_messages (company_id, integration_id, contact_id, direction, external_id, phone, body, status, author_id, sent_at)
			VALUES ($1, nullif($2, '')::uuid, $3, $4, nullif($5, ''), $6, $7, $8, nullif($9, '')::uuid, $10)
			ON CONFLICT (integration_id, external_id) WHERE external_id IS NOT NULL DO NOTHING
			RETURNING id::text`,
			m.CompanyID, m.IntegrationID, m.ContactID, m.Direction, m.ExternalID, m.Phone, m.Body, m.Status, m.AuthorID, m.At).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already stored
		} else if err != nil {
			return err
		}
		inserted = true
		var name string
		_ = tx.QueryRow(ctx, `SELECT name FROM crm_contacts WHERE id = $1`, m.ContactID).Scan(&name)
		typ := "message.received"
		if m.Direction == "out" {
			typ = "message.sent"
		}
		if err := emit(ctx, tx, m.CompanyID, a, "contact", m.ContactID, typ, map[string]any{
			"target": name, "messageId": id, "preview": truncate(m.Body, 140), "channel": "whatsapp",
		}); err != nil {
			return err
		}
		// The inbox line moves with each message, in the same transaction.
		return syncConversation(ctx, tx, m.CompanyID, m.ContactID, m.Direction == "in", m.Direction == "out")
	})
	return id, inserted, err
}

func (s *PgStore) FinishMessage(ctx context.Context, id, status, externalID, errText string) error {
	err := s.finishMessage(ctx, id, status, externalID, errText)
	if uniqueViolation(err, "crm_messages_external_uidx") {
		// The phone reported the same message meanwhile: keep the status, drop the id.
		err = s.finishMessage(ctx, id, status, "", errText)
	}
	return err
}

func (s *PgStore) finishMessage(ctx context.Context, id, status, externalID, errText string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// A provider that repeats ids must not break the send: keep the id only if it's new.
		var companyID, contactID, channel string
		err := tx.QueryRow(ctx, `UPDATE crm_messages m SET status = $2, error = nullif($4, ''),
			external_id = CASE WHEN nullif($3, '') IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM crm_messages o WHERE o.integration_id = m.integration_id AND o.external_id = $3 AND o.id <> m.id)
				THEN $3 ELSE m.external_id END
			WHERE m.id = $1 RETURNING m.company_id::text, m.contact_id::text, m.channel`, id, status, externalID, errText).Scan(&companyID, &contactID, &channel)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		// A reply that didn't go out leaves the client waiting again.
		if status == "failed" && channel == "whatsapp" {
			return syncConversation(ctx, tx, companyID, contactID, false, false)
		}
		return nil
	})
}

var statusRank = []string{"sending", "sent", "delivered", "read"}

// MessageStatus applies a delivery update; it never goes backwards (read stays read).
func (s *PgStore) MessageStatus(ctx context.Context, integrationID, externalID, status string) error {
	if externalID == "" {
		return nil
	}
	if status == "failed" {
		_, err := s.db.Exec(ctx, `UPDATE crm_messages SET status = 'failed' WHERE integration_id = $1 AND external_id = $2 AND direction = 'out' AND status IN ('sending', 'sent')`, integrationID, externalID)
		return err
	}
	rank := slices.Index(statusRank, status)
	if rank < 0 {
		return nil
	}
	_, err := s.db.Exec(ctx, `UPDATE crm_messages SET status = $3 WHERE integration_id = $1 AND external_id = $2 AND direction = 'out'
		AND array_position($4::text[], status) < $5`, integrationID, externalID, status, statusRank, rank+1)
	return err
}

func (s *PgStore) Messages(ctx context.Context, companyID, contactID string, limit int) ([]Message, error) {
	rows, err := s.db.Query(ctx, `
		SELECT * FROM (
			SELECT m.id::text, m.direction, m.body, m.status, coalesce(m.error, ''), coalesce(u.name, ''), coalesce(i.name, ''), m.sent_at,
			       m.channel, coalesce(m.subject, '')
			FROM crm_messages m
			LEFT JOIN users u ON u.id = m.author_id
			LEFT JOIN crm_integrations i ON i.id = m.integration_id
			WHERE m.company_id = $1 AND m.contact_id = $2
			ORDER BY m.sent_at DESC, m.created_at DESC LIMIT $3
		) t ORDER BY sent_at, id`, companyID, contactID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Message, error) {
		var m Message
		return m, r.Scan(&m.ID, &m.Direction, &m.Body, &m.Status, &m.Error, &m.Author, &m.Integration, &m.SentAt, &m.Channel, &m.Subject)
	})
}

func (s *PgStore) ActiveWhatsApp(ctx context.Context, companyID string) ([]Integration, error) {
	rows, err := s.db.Query(ctx, `SELECT `+integrationCols+` FROM crm_integrations
		WHERE company_id = $1 AND kind = 'whatsapp' AND status = 'active' ORDER BY created_at`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Integration, error) { return s.scanIntegration(r) })
}

func (s *PgStore) WahaSessionInUse(ctx context.Context, session, exceptCompanyID string) (bool, error) {
	var used bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_integrations
		WHERE kind = 'whatsapp' AND config->>'provider' = 'waha' AND config->>'session' = $1 AND company_id <> $2)`, session, exceptCompanyID).Scan(&used)
	return used, err
}

func (s *PgStore) LastConversationIntegration(ctx context.Context, companyID, contactID string) (string, error) {
	var id string
	err := s.db.QueryRow(ctx, `SELECT coalesce(integration_id::text, '') FROM crm_messages
		WHERE company_id = $1 AND contact_id = $2 AND integration_id IS NOT NULL
		ORDER BY (direction = 'in') DESC, sent_at DESC LIMIT 1`, companyID, contactID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ClaimOutgoing links a message the phone reports as sent by the company
// (fromMe) to the one the CRM itself just sent, so it isn't stored twice.
func (s *PgStore) ClaimOutgoing(ctx context.Context, integrationID, contactID, body, externalID string) (bool, error) {
	if externalID == "" {
		return false, nil
	}
	tag, err := s.db.Exec(ctx, `UPDATE crm_messages SET external_id = $4,
		status = CASE WHEN status = 'sending' THEN 'sent' ELSE status END
		WHERE id = (SELECT id FROM crm_messages WHERE integration_id = $1 AND contact_id = $2 AND direction = 'out'
			AND external_id IS NULL AND body = $3 AND sent_at > now() - interval '10 minutes' ORDER BY sent_at DESC LIMIT 1)
		AND NOT EXISTS (SELECT 1 FROM crm_messages WHERE integration_id = $1 AND external_id = $4)`, integrationID, contactID, body, externalID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
