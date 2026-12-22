package crm

import (
	"net"
	"slices"
	"strings"
	"testing"
)

func TestGuess(t *testing.T) {
	for key, want := range map[string]Target{
		"Nome":                      TName,
		"Seu E-mail":                TEmail,
		"WhatsApp":                  TPhone,
		"Telefone (WhatsApp)":       TPhone,
		"Qual o seu telefone?":      TPhone,
		"contact.phone_number":      TPhone,
		"lead.email":                TEmail,
		"Empresa":                   TCompany,
		"CNPJ":                      TCNPJ,
		"Mensagem":                  TNote,
		"orçamento":                 TValue,
		"Orçamento estimado":        TValue,
		"utm_source":                "",
		"first_name":                tFirstName,
		"data.attributes.full_name": TName,
	} {
		if got := Guess(key); got != want {
			t.Errorf("Guess(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestMapFields(t *testing.T) {
	flat := map[string]string{
		"first_name": "Ana", "last_name": "Lima", "telefone": "(11) 98888-7777", "email": "ana@x.com",
		"mensagem": "Quero um orçamento", "utm_source": "instagram", "codigo_interno": "A1",
	}
	r, used := MapFields(flat, map[string]string{"codigo_interno": "externalId"})
	if r.Name != "Ana Lima" || r.Phone != "(11) 98888-7777" || r.Email != "ana@x.com" || r.ExternalID != "A1" {
		t.Fatalf("unexpected record: %+v", r)
	}
	if !strings.Contains(r.Note, "Quero um orçamento") || !strings.Contains(r.Note, "Utm source: instagram") {
		t.Fatalf("leftovers should go to the note: %q", r.Note)
	}
	if used["utm_source"] != "" || used["telefone"] != TPhone {
		t.Fatalf("unexpected mapping: %v", used)
	}
	// "ignore" drops a field entirely.
	r, _ = MapFields(map[string]string{"nome": "Bia", "lixo": "x"}, map[string]string{"lixo": "ignore"})
	if r.Note != "" {
		t.Fatalf("ignored field leaked into note: %q", r.Note)
	}
}

func TestParseMoney(t *testing.T) {
	for in, want := range map[string]int64{
		"R$ 1.234,56": 123456, "1234,5": 123450, "1,234.56": 123456, "1500": 150000,
		"1.500": 150000, "12.5": 1250, " R$ 99 ": 9900,
	} {
		if got, ok := ParseMoney(in); !ok || got != want {
			t.Errorf("ParseMoney(%q) = %d,%v want %d", in, got, ok, want)
		}
	}
	if _, ok := ParseMoney("abc"); ok {
		t.Error("ParseMoney(abc) should fail")
	}
}

func TestParsePayload(t *testing.T) {
	recs, err := ParsePayload("application/json", []byte(`{"lead":{"name":"Ana","phones":["11 9999-8888"]},"value":1500}`))
	if err != nil || len(recs) != 1 || recs[0]["lead.name"] != "Ana" || recs[0]["value"] != "1500" || recs[0]["lead.phones"] != "11 9999-8888" {
		t.Fatalf("json: %v %v", recs, err)
	}
	recs, err = ParsePayload("application/x-www-form-urlencoded", []byte("nome=Jo%C3%A3o&telefone=11988887777"))
	if err != nil || recs[0]["nome"] != "João" {
		t.Fatalf("form: %v %v", recs, err)
	}
	recs, err = ParsePayload("", []byte(`[{"nome":"A"},{"nome":"B"}]`))
	if err != nil || len(recs) != 2 {
		t.Fatalf("list: %v %v", recs, err)
	}
	if _, err := ParsePayload("application/json", []byte(`not json`)); err == nil {
		t.Fatal("expected error")
	}
	form := "--x\r\nContent-Disposition: form-data; name=\"nome\"\r\n\r\nAna\r\n" +
		"--x\r\nContent-Disposition: form-data; name=\"foto\"; filename=\"a.png\"\r\n\r\nbytes\r\n--x--\r\n"
	recs, err = ParsePayload("multipart/form-data; boundary=x", []byte(form))
	if err != nil || recs[0]["nome"] != "Ana" || recs[0]["foto"] != "" {
		t.Fatalf("multipart: %v %v", recs, err)
	}
}

func TestPhoneCandidates(t *testing.T) {
	has := func(d, want string) bool { return slices.Contains(phoneCandidates(d), want) }
	for _, c := range [][2]string{
		{"11988887777", "5511988887777"},
		{"5511988887777", "11988887777"},
		{"5511988887777", "551188887777"}, // WhatsApp without the ninth digit
		{"551188887777", "11988887777"},
		{"1188887777", "11988887777"},
	} {
		if !has(c[0], c[1]) {
			t.Errorf("phoneCandidates(%s) should have %s: %v", c[0], c[1], phoneCandidates(c[0]))
		}
	}
	if has("1133334444", "11933334444") || has("11933334444", "1133334444") {
		t.Error("a landline has no ninth digit")
	}
	if got := phoneCandidates("14155552671000"); len(got) != 1 {
		t.Errorf("foreign number should stay as it is: %v", got)
	}
}

func TestRecordClean(t *testing.T) {
	r := Record{Phone: "12", Email: "x@", Company: "Padaria", Value: "R$ 10,00"}
	v, err := r.clean()
	if err != nil || v != 1000 || r.Phone != "" || r.Email != "" || r.Name != "Padaria" {
		t.Fatalf("clean: %+v %d %v", r, v, err)
	}
	if !strings.Contains(r.Note, "Telefone informado: 12") {
		t.Fatalf("bad phone should be kept in the note: %q", r.Note)
	}
	if _, err := (&Record{Note: "só texto"}).clean(); err == nil {
		t.Fatal("record without any identity should fail")
	}
}

func TestBlockedAddresses(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "10.0.0.5", "192.168.1.1", "169.254.169.254", "::1"} {
		if !blocked(net.ParseIP(ip)) {
			t.Errorf("%s should be blocked", ip)
		}
	}
	if blocked(net.ParseIP("8.8.8.8")) {
		t.Error("public address blocked")
	}
}
