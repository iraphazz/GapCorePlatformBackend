package crm

// E-mail from the CRM: the seller writes to a contact, the message goes out
// through the company's SMTP with the seller as Reply-To, and stays in the
// contact's conversation and history. Also: editing and deleting notes.

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

// Mailer sends e-mail (platform/mail.Sender fits).
type Mailer interface {
	Enabled() bool
	SendCRM(ctx context.Context, to, replyTo, fromName, subject, text string) error
}

func (s *Service) WithMailer(m Mailer) *Service {
	s.mailer = m
	return s
}

var ErrNoEmail = errors.New("contact has no e-mail")

func (s *PgStore) InsertEmail(ctx context.Context, companyID string, a Actor, contactID, to, subject, body, status, errText string) (Message, error) {
	var m Message
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO crm_messages (company_id, contact_id, channel, direction, email, subject, body, status, error, author_id)
			VALUES ($1, $2, 'email', 'out', $3, $4, $5, $6, nullif($7, ''), nullif($8, '')::uuid)
			RETURNING id::text, sent_at`, companyID, contactID, to, subject, body, status, errText, a.UserID).Scan(&m.ID, &m.SentAt)
		if err != nil {
			return err
		}
		m.Direction, m.Body, m.Status, m.Error, m.Author, m.Channel, m.Subject = "out", body, status, errText, a.Name, "email", subject
		var name string
		_ = tx.QueryRow(ctx, `SELECT name FROM crm_contacts WHERE id = $1`, contactID).Scan(&name)
		return emit(ctx, tx, companyID, a, "contact", contactID, "message.sent", map[string]any{
			"target": name, "messageId": m.ID, "preview": truncate(subject, 140), "channel": "email", "ok": status == "sent",
		})
	})
	return m, err
}

// SendEmail writes to a contact by e-mail.
func (s *Service) SendEmail(ctx context.Context, u auth.User, contactID, subject, body string) (Message, error) {
	pg, err := s.pgStore()
	if err != nil {
		return Message{}, err
	}
	if s.mailer == nil || !s.mailer.Enabled() {
		return Message{}, &FieldError{"body", "O envio de e-mail não está configurado no servidor (SMTP)."}
	}
	subject = collapse(subject)
	body = strings.TrimSpace(body)
	if subject == "" {
		return Message{}, &FieldError{"subject", "Escreva o assunto."}
	}
	if body == "" {
		return Message{}, &FieldError{"body", "Escreva a mensagem."}
	}
	if utf8.RuneCountInString(subject) > 300 || utf8.RuneCountInString(body) > 20000 {
		return Message{}, &FieldError{"body", "A mensagem ficou grande demais."}
	}
	c, err := s.store.Contact(ctx, u.CompanyID, contactID)
	if err != nil {
		return Message{}, err
	}
	if c.Email == "" {
		return Message{}, &FieldError{"email", "Esse contato não tem e-mail. Cadastre um primeiro."}
	}
	ctx2, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	status, errText := "sent", ""
	if err := s.mailer.SendCRM(ctx2, c.Email, u.Email, u.Name, subject, body); err != nil {
		s.log.Warn("crm e-mail failed", "err", err)
		status, errText = "failed", "Não conseguimos enviar: "+truncate(err.Error(), 200)
	}
	return pg.InsertEmail(ctx, u.CompanyID, actorOf(u), c.ID, c.Email, subject, body, status, errText)
}

/* ── Anotações: editar e excluir ────────────────────────────────────────── */

func (s *PgStore) NoteMeta(ctx context.Context, companyID, id string) (author, entityType, entityID string, err error) {
	var d, c, o *string
	err = s.db.QueryRow(ctx, `SELECT coalesce(author_id::text, ''), deal_id::text, contact_id::text, organization_id::text
		FROM crm_notes WHERE company_id = $1 AND id = $2 AND deleted_at IS NULL`, companyID, id).Scan(&author, &d, &c, &o)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", ErrNotFound
	}
	switch {
	case d != nil:
		entityType, entityID = "deal", *d
	case c != nil:
		entityType, entityID = "contact", *c
	case o != nil:
		entityType, entityID = "organization", *o
	}
	return
}

func (s *PgStore) EditNote(ctx context.Context, companyID string, a Actor, id, body string, deleted bool) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var et, eid string
		var d, c, o *string
		err := tx.QueryRow(ctx, `UPDATE crm_notes SET body = CASE WHEN $3 = '' THEN body ELSE $3 END,
			deleted_at = CASE WHEN $4 THEN now() ELSE deleted_at END, updated_at = now()
			WHERE company_id = $1 AND id = $2 AND deleted_at IS NULL
			RETURNING deal_id::text, contact_id::text, organization_id::text`, companyID, id, body, deleted).Scan(&d, &c, &o)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		switch {
		case d != nil:
			et, eid = "deal", *d
		case c != nil:
			et, eid = "contact", *c
		default:
			et, eid = "organization", str(o)
		}
		typ := "note.updated"
		if deleted {
			typ = "note.deleted"
		}
		return emit(ctx, tx, companyID, a, et, eid, typ, map[string]any{"noteId": id, "preview": truncate(body, 140)})
	})
}

// EditNote changes (body != "") or deletes a note: its author, or a manager.
func (s *Service) EditNote(ctx context.Context, u auth.User, id, body string, deleted bool) error {
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	author, et, eid, err := pg.NoteMeta(ctx, u.CompanyID, id)
	if err != nil {
		return err
	}
	if err := s.canSee(ctx, u, et, eid); err != nil {
		return err
	}
	if author != u.ID && !seesAll(u) {
		return &FieldError{"body", "Só quem escreveu (ou um gestor) pode mudar essa anotação."}
	}
	if !deleted {
		body = strings.TrimSpace(body)
		if body == "" {
			return &FieldError{"body", "Escreva a anotação."}
		}
		if utf8.RuneCountInString(body) > 20000 {
			return &FieldError{"body", "A anotação ficou grande demais."}
		}
	}
	return pg.EditNote(ctx, u.CompanyID, actorOf(u), id, body, deleted)
}
