// Package mail sends transactional e-mail (invitations). SMTP when configured;
// otherwise messages only go to the log, which is enough in development.
package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/smtp"
	"strings"
	"time"
)

type Message struct {
	To      string
	Subject string
	Text    string
	// Optional: answers go to ReplyTo; FromName replaces the display name of SMTP_FROM.
	ReplyTo  string
	FromName string
}

type Sender interface {
	Send(ctx context.Context, m Message) error
	// Enabled is false for the log-only sender: callers then show the link instead.
	Enabled() bool
}

type SMTPConfig struct {
	Host     string
	Port     string
	User     string
	Password string
	From     string // "GapCore <no-reply@gapcore.com>"
}

func New(c SMTPConfig, log *slog.Logger) Sender {
	if c.Host == "" {
		return logSender{log}
	}
	return &smtpSender{c}
}

type logSender struct{ log *slog.Logger }

func (l logSender) Enabled() bool { return false }

func (l logSender) Send(ctx context.Context, m Message) error {
	l.log.InfoContext(ctx, "e-mail not sent (SMTP_HOST empty)", "to", m.To, "subject", m.Subject, "body", m.Text)
	return nil
}

type smtpSender struct{ c SMTPConfig }

func (s *smtpSender) Enabled() bool { return true }

func (s *smtpSender) Send(ctx context.Context, m Message) error {
	if strings.ContainsAny(m.To+m.Subject+m.ReplyTo+m.FromName, "\r\n") {
		return errors.New("mail: header injection")
	}
	addr := net.JoinHostPort(s.c.Host, s.c.Port)
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("mail: dial %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	c, err := smtp.NewClient(conn, s.c.Host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()

	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: s.c.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
	}
	if s.c.User != "" {
		// PlainAuth refuses to send credentials without TLS (except to localhost).
		if err := c.Auth(smtp.PlainAuth("", s.c.User, s.c.Password, s.c.Host)); err != nil {
			return err
		}
	}
	from, err := envelope(s.c.From)
	if err != nil {
		return err
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	if err := c.Rcpt(m.To); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	fromHeader := s.c.From
	if m.FromName != "" {
		fromHeader = mime.QEncoding.Encode("utf-8", m.FromName) + " <" + from + ">"
	}
	replyTo := ""
	if m.ReplyTo != "" {
		replyTo = "Reply-To: " + m.ReplyTo + "\r\n"
	}
	msg := "From: " + fromHeader + "\r\n" +
		replyTo +
		"To: " + m.To + "\r\n" +
		"Subject: " + mime.QEncoding.Encode("utf-8", m.Subject) + "\r\n" +
		"Date: " + time.Now().Format(time.RFC1123Z) + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\n" +
		strings.ReplaceAll(m.Text, "\n", "\r\n")
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// "GapCore <no-reply@gapcore.com>" → "no-reply@gapcore.com"
func envelope(from string) (string, error) {
	if i, j := strings.LastIndex(from, "<"), strings.LastIndex(from, ">"); i >= 0 && j > i {
		from = from[i+1 : j]
	}
	if !strings.Contains(from, "@") {
		return "", fmt.Errorf("mail: invalid SMTP_FROM %q", from)
	}
	return from, nil
}
