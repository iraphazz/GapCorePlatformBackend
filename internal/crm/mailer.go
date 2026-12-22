package crm

import (
	"context"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
)

// MailAdapter turns the platform's mail.Sender into the CRM's Mailer.
type MailAdapter struct{ Sender mail.Sender }

func (m MailAdapter) Enabled() bool { return m.Sender != nil && m.Sender.Enabled() }

func (m MailAdapter) SendCRM(ctx context.Context, to, replyTo, fromName, subject, text string) error {
	return m.Sender.Send(ctx, mail.Message{To: to, Subject: subject, Text: text, ReplyTo: replyTo, FromName: fromName})
}
