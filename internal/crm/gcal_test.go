package crm

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestEventBody(t *testing.T) {
	s := &Service{intCfg: IntegrationConfig{AppURL: "https://app.gapcore.com/"}}
	dur := 45
	task := Task{
		ID: "t1", Kind: "meeting", Title: "Apresentar a proposta", Notes: "Levar o contrato",
		DueAt:       time.Date(2026, 11, 6, 14, 0, 0, 0, brt),
		DurationMin: &dur,
		Deal:        &Ref{ID: "d1", Name: "Site novo"},
		Contact:     &ContactRef{ID: "c1", Name: "Ana", Phone: "(31) 98888-7777", Email: "ana@cliente.com"},
	}
	b := s.eventBody(task, []string{"ana@cliente.com", "socio@cliente.com"}, true, true)
	if b["summary"] != "Apresentar a proposta" {
		t.Fatalf("summary = %v", b["summary"])
	}
	start := b["start"].(map[string]string)["dateTime"]
	end := b["end"].(map[string]string)["dateTime"]
	if start != "2026-11-06T14:00:00-03:00" || end != "2026-11-06T14:45:00-03:00" {
		t.Fatalf("start/end = %s %s", start, end)
	}
	desc := b["description"].(string)
	for _, want := range []string{"Levar o contrato", "Negociação: Site novo", "Cliente: Ana", "https://app.gapcore.com/#/crm/tasks"} {
		if !strings.Contains(desc, want) {
			t.Errorf("description misses %q: %s", want, desc)
		}
	}
	att := b["attendees"].([]map[string]any)
	if len(att) != 2 || att[0]["displayName"] != "Ana" || att[1]["displayName"] != nil {
		t.Fatalf("attendees = %v", att)
	}
	if _, ok := b["conferenceData"].(map[string]any)["createRequest"]; !ok {
		t.Fatal("no Meet request")
	}

	// No duration: half an hour. Meet off on an update: removed.
	task.DurationMin = nil
	b = s.eventBody(task, nil, false, false)
	if b["end"].(map[string]string)["dateTime"] != "2026-11-06T14:30:00-03:00" {
		t.Fatalf("default end = %v", b["end"])
	}
	if v, ok := b["conferenceData"]; !ok || v != nil {
		t.Fatalf("conferenceData = %v, want explicit null", v)
	}
	if len(b["attendees"].([]map[string]any)) != 0 {
		t.Fatal("attendees should be an empty list")
	}
}

func TestCleanGuests(t *testing.T) {
	g, err := cleanGuests([]string{" Ana@Cliente.com ", "ana@cliente.com", "", "bob@x.com.br"})
	if err != nil || len(g) != 2 || g[0] != "ana@cliente.com" {
		t.Fatalf("got %v %v", g, err)
	}
	if _, err := cleanGuests([]string{"sem-arroba"}); err == nil {
		t.Fatal("want error for a bad address")
	}
}

func TestIDTokenEmail(t *testing.T) {
	tok := func(payload string) string {
		return "x." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".y"
	}
	if e := idTokenEmail(tok(`{"aud":"cid","email":"Davi@Gmail.com"}`), "cid"); e != "davi@gmail.com" {
		t.Fatalf("email = %q", e)
	}
	if e := idTokenEmail(tok(`{"aud":"other","email":"a@b.com"}`), "cid"); e != "" {
		t.Fatalf("wrong audience accepted: %q", e)
	}
}

func TestCalendarTouched(t *testing.T) {
	done := true
	if calendarTouched(TaskFields{Done: &done}) {
		t.Fatal("completing a task must not touch the event")
	}
	title := "x"
	if !calendarTouched(TaskFields{Title: &title}) {
		t.Fatal("a new title must update the event")
	}
}

func TestPhoneBR(t *testing.T) {
	for in, want := range map[string]string{
		"5531977776666": "(31) 97777-6666",
		"21988884321":   "(21) 98888-4321",
		"1133334444":    "(11) 3333-4444",
		"":              "",
		"14155550100":   "(14) 15555-0100",
		"441234567890":  "+441234567890",
	} {
		if got := phoneBR(in); got != want {
			t.Errorf("phoneBR(%q) = %q, want %q", in, got, want)
		}
	}
}
