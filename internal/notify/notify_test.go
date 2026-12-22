package notify

import (
	"testing"
	"time"
)

func TestHelpers(t *testing.T) {
	if got := brl(1234567); got != "R$ 12.345,67" {
		t.Fatalf("brl = %q", got)
	}
	if got := brl(5000); got != "R$ 50,00" {
		t.Fatalf("brl = %q", got)
	}
	if !hasField(map[string]any{"fields": []any{"title", "owner"}}, "owner") || hasField(map[string]any{}, "owner") {
		t.Fatal("hasField")
	}
	if Link("deal", "x") != "crm/negociacao-x" || Link("task", "x") != "crm/tasks" {
		t.Fatal("link")
	}
	s := NewService(nil, nil, "", nil)
	now := time.Now().In(s.brt)
	at := time.Date(now.Year(), now.Month(), now.Day(), 14, 30, 0, 0, s.brt)
	if got := s.when(at); got != "Hoje às 14:30" {
		t.Fatalf("when = %q", got)
	}
	if got := s.when(at.AddDate(0, 0, 1)); got != "Amanhã às 14:30" {
		t.Fatalf("when = %q", got)
	}
	if got := cut("abcdef", 4); got != "abc…" {
		t.Fatalf("cut = %q", got)
	}
}
