package crm

import (
	"strings"
	"testing"
	"time"
)

func TestSheetCSVURL(t *testing.T) {
	got, err := sheetCSVURL("https://docs.google.com/spreadsheets/d/abc_123-X/edit#gid=42")
	if err != nil || got != "https://docs.google.com/spreadsheets/d/abc_123-X/export?format=csv&gid=42" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := sheetCSVURL("ftp://x"); err == nil {
		t.Fatal("ftp accepted")
	}
	if got, _ := sheetCSVURL("https://site.com/clientes.csv"); got != "https://site.com/clientes.csv" {
		t.Fatalf("plain csv changed: %q", got)
	}
}

func TestParseCSV(t *testing.T) {
	rows, err := parseCSV("Nome;Telefone;E-mail\nMaria;11 98888-7777;maria@x.com\n;;\nJoão;;\n")
	if err != nil || len(rows) != 2 || rows[0]["Telefone"] != "11 98888-7777" || rows[1]["Nome"] != "João" {
		t.Fatalf("rows %v %v", rows, err)
	}
}

func TestAddr(t *testing.T) {
	e, n := addr(`"Maria Souza" <Maria@Padaria.com.br>`)
	if e != "maria@padaria.com.br" || n != "Maria Souza" {
		t.Fatalf("%q %q", e, n)
	}
	if e, _ := addr("ze@x.com"); e != "ze@x.com" {
		t.Fatalf("%q", e)
	}
}

func TestBuildICS(t *testing.T) {
	d := 45
	now := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	ics := buildICS("Agenda", []Task{
		{ID: "t1", Kind: "call", Title: "Ligar, confirmar; proposta", DueAt: now.Add(time.Hour), DurationMin: &d, Contact: &ContactRef{Name: "Ana"}},
		{ID: "t2", Kind: "task", Title: "Feita", DueAt: now, DoneAt: &now},
	}, false, now)
	for _, want := range []string{"BEGIN:VCALENDAR\r\n", "UID:task-t1@gapcore", "DTSTART:20261105T130000Z", "DTEND:20261105T134500Z", `Ligação: Ligar\, confirmar\; proposta — Ana`} {
		if !strings.Contains(ics, want) {
			t.Fatalf("missing %q in\n%s", want, ics)
		}
	}
	if strings.Contains(ics, "task-t2") {
		t.Fatal("done task included")
	}
	for _, l := range strings.Split(ics, "\r\n") {
		if len(l) > 75 {
			t.Fatalf("line not folded: %q", l)
		}
	}
}

func TestHTMLToText(t *testing.T) {
	if got := htmlToText("<p>Olá&nbsp;<b>Ana</b></p><style>x{}</style><div>Tudo bem?</div>"); got != "Olá Ana\nTudo bem?" {
		t.Fatalf("%q", got)
	}
}

func TestFieldKey(t *testing.T) {
	for in, want := range map[string]string{"Data de aniversário": "data_de_aniversario", "123 campo": "campo_123_campo", "  Tipo  ": "tipo"} {
		if got := fieldKey(in); got != want {
			t.Errorf("fieldKey(%q) = %q, want %q", in, got, want)
		}
	}
}
