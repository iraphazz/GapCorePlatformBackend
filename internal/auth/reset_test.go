package auth

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/mail"
)

type captureMail struct {
	mu   sync.Mutex
	sent []mail.Message
	done chan struct{}
}

func (c *captureMail) Enabled() bool { return true }

func (c *captureMail) Send(_ context.Context, m mail.Message) error {
	c.mu.Lock()
	c.sent = append(c.sent, m)
	c.mu.Unlock()
	c.done <- struct{}{}
	return nil
}

func TestPasswordReset(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	box := &captureMail{done: make(chan struct{}, 4)}
	svc := NewService(st, nil, ServiceConfig{SessionTTL: time.Hour, SessionTTLShort: time.Hour}).
		WithMail(box, "https://app.example/", slog.Default())
	if _, err := svc.CreatePasswordUser(ctx, testCompany, RoleSeller, "ana@example.com", "Ana Lima", "old-password"); err != nil {
		t.Fatal(err)
	}
	old, err := svc.Login(ctx, "ana@example.com", "old-password", false, Client{})
	if err != nil {
		t.Fatal(err)
	}

	// Unknown e-mail: same answer, nothing sent.
	if err := svc.RequestPasswordReset(ctx, "nobody@example.com", Client{}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RequestPasswordReset(ctx, " ANA@example.com ", Client{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-box.done:
	case <-time.After(2 * time.Second):
		t.Fatal("reset e-mail not sent")
	}
	if len(box.sent) != 1 || box.sent[0].To != "ana@example.com" {
		t.Fatalf("sent %+v", box.sent)
	}
	_, link, ok := strings.Cut(box.sent[0].Text, "https://app.example/#/redefinir-senha/")
	if !ok {
		t.Fatalf("no link in %q", box.sent[0].Text)
	}
	token := strings.Fields(link)[0]

	if email, err := svc.CheckPasswordReset(ctx, token); err != nil || email != "ana@example.com" {
		t.Fatalf("check: %q %v", email, err)
	}
	if _, err := svc.ResetPassword(ctx, token, "short", false, Client{}); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("weak password: %v", err)
	}
	if _, err := svc.ResetPassword(ctx, token, "new-password", false, Client{}); err != nil {
		t.Fatal(err)
	}
	// One use only, the old session is gone, the new password works.
	if _, err := svc.ResetPassword(ctx, token, "another-pass", false, Client{}); !errors.Is(err, ErrResetInvalid) {
		t.Fatalf("reuse: %v", err)
	}
	if _, _, _, err := svc.Authenticate(ctx, old.Token); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("old session survived: %v", err)
	}
	if _, err := svc.Login(ctx, "ana@example.com", "old-password", false, Client{}); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("old password still works: %v", err)
	}
	if _, err := svc.Login(ctx, "ana@example.com", "new-password", false, Client{}); err != nil {
		t.Fatal(err)
	}
	// A disabled account: the link is refused and nothing changes.
	if err := svc.RequestPasswordReset(ctx, "ana@example.com", Client{}); err != nil {
		t.Fatal(err)
	}
	<-box.done
	_, link, _ = strings.Cut(box.sent[len(box.sent)-1].Text, "/#/redefinir-senha/")
	token = strings.Fields(link)[0]
	u, _ := st.UserByEmail(ctx, "ana@example.com")
	u.Status = "disabled"
	st.users[u.ID] = u
	if _, err := svc.ResetPassword(ctx, token, "third-password", false, Client{}); !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("disabled: %v", err)
	}
	if st.users[u.ID].PasswordHash != u.PasswordHash {
		t.Fatal("password of a disabled account changed")
	}
	if _, err := svc.CheckPasswordReset(ctx, token); err != nil {
		t.Fatalf("link spent on a refused reset: %v", err)
	}
}
