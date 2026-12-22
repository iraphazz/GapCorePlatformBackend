package crm

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"testing"
)

func TestWaPhone(t *testing.T) {
	for in, want := range map[string]string{
		"5511988887777@c.us":              "5511988887777",
		"5511988887777@s.whatsapp.net":    "5511988887777",
		"whatsapp:+5511988887777":         "5511988887777",
		"5511988887777:12@s.whatsapp.net": "5511988887777",
		"120363000000@g.us":               "",
		"status@broadcast":                "",
		"(11) 98888-7777":                 "11988887777",
	} {
		if got := waPhone(in); got != want {
			t.Errorf("waPhone(%q) = %q, want %q", in, got, want)
		}
	}
	if toWhatsApp("11988887777") != "5511988887777" || toWhatsApp("5511988887777") != "5511988887777" {
		t.Error("toWhatsApp should add 55 only when missing")
	}
}

func TestParseWAHA(t *testing.T) {
	msgs, err := parseWAHA([]byte(`{"event":"message.any","session":"default","payload":{"id":"true_5511988887777@c.us_ABC","timestamp":1730000000,"from":"5511988887777@c.us","fromMe":false,"body":"Oi, quero um orçamento","_data":{"notifyName":"Renata"}}}`))
	if err != nil || len(msgs) != 1 {
		t.Fatalf("%v %v", msgs, err)
	}
	m := msgs[0]
	if m.Phone != "5511988887777" || m.Name != "Renata" || m.Text != "Oi, quero um orçamento" || m.FromMe || m.ExternalID == "" {
		t.Fatalf("unexpected: %+v", m)
	}
	// Sent from the phone itself: the client is the "to".
	msgs, _ = parseWAHA([]byte(`{"event":"message.any","payload":{"id":"x","from":"5541999990000@c.us","to":"5511988887777@c.us","fromMe":true,"body":"Bom dia!"}}`))
	if len(msgs) != 1 || msgs[0].Phone != "5511988887777" || !msgs[0].FromMe {
		t.Fatalf("fromMe: %+v", msgs)
	}
	// Groups are ignored; acks become status updates.
	if msgs, _ := parseWAHA([]byte(`{"event":"message","payload":{"from":"1203@g.us","body":"oi"}}`)); len(msgs) != 0 {
		t.Fatal("group should be ignored")
	}
	msgs, _ = parseWAHA([]byte(`{"event":"message.ack","payload":{"id":"x","ack":3}}`))
	if len(msgs) != 1 || msgs[0].Status != "read" {
		t.Fatalf("ack: %+v", msgs)
	}
}

func TestParseMeta(t *testing.T) {
	body := []byte(`{"entry":[{"changes":[{"value":{"contacts":[{"wa_id":"5511988887777","profile":{"name":"Renata"}}],
		"messages":[{"from":"5511988887777","id":"wamid.1","timestamp":"1730000000","type":"text","text":{"body":"Olá"}}],
		"statuses":[{"id":"wamid.0","status":"read"}]}}]}]}`)
	mac := hmac.New(sha256.New, []byte("segredo"))
	mac.Write(body)
	h := http.Header{}
	h.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	msgs, err := parseMeta(body, h, "segredo")
	if err != nil || len(msgs) != 2 || msgs[0].Name != "Renata" || msgs[0].Text != "Olá" || msgs[1].Status != "read" {
		t.Fatalf("%+v %v", msgs, err)
	}
	h.Set("X-Hub-Signature-256", "sha256=bad")
	if _, err := parseMeta(body, h, "segredo"); !errors.Is(err, ErrForbidden) {
		t.Fatal("bad signature must be refused")
	}
}

func TestParseCustomGateways(t *testing.T) {
	cases := map[string]struct {
		ct, body          string
		phone, text, name string
		fromMe            bool
	}{
		"evolution": {"application/json", `{"event":"messages.upsert","instance":"loja","data":{"key":{"remoteJid":"5511988887777@s.whatsapp.net","fromMe":false,"id":"3EB0"},"pushName":"Renata","message":{"conversation":"Oi!"}}}`,
			"5511988887777", "Oi!", "Renata", false},
		"evolution extended": {"application/json", `{"data":{"key":{"remoteJid":"5511988887777@s.whatsapp.net","fromMe":true,"id":"3EB1"},"message":{"extendedTextMessage":{"text":"Respondendo"}}}}`,
			"5511988887777", "Respondendo", "", true},
		"z-api": {"application/json", `{"phone":"5511988887777","fromMe":false,"messageId":"Z1","senderName":"Renata","text":{"message":"Quero saber o preço"}}`,
			"5511988887777", "Quero saber o preço", "Renata", false},
		"twilio": {"application/x-www-form-urlencoded", "From=whatsapp%3A%2B5511988887777&Body=Ol%C3%A1&ProfileName=Renata&MessageSid=SM1",
			"5511988887777", "Olá", "Renata", false},
	}
	for name, c := range cases {
		msgs, err := parseCustom(c.ct, []byte(c.body), map[string]any{})
		if err != nil || len(msgs) != 1 {
			t.Errorf("%s: %v %v", name, msgs, err)
			continue
		}
		m := msgs[0]
		if m.Phone != c.phone || m.Text != c.text || m.Name != c.name || m.FromMe != c.fromMe || m.ExternalID == "" {
			t.Errorf("%s: got %+v", name, m)
		}
	}
	// Explicit paths win over guessing.
	msgs, _ := parseCustom("application/json", []byte(`{"cliente":{"fone":"11988887777"},"conteudo":"oi"}`),
		map[string]any{"inPhone": "cliente.fone", "inText": "conteudo"})
	if len(msgs) != 1 || msgs[0].Phone != "11988887777" || msgs[0].Text != "oi" {
		t.Fatalf("explicit paths: %+v", msgs)
	}
}

func TestMaskSecrets(t *testing.T) {
	cfg := map[string]any{"provider": "meta", "accessToken": "EAAB123", "phoneNumberId": "99"}
	m := maskConfig(cfg)
	if m["accessToken"] == "EAAB123" || m["phoneNumberId"] != "99" {
		t.Fatalf("mask: %v", m)
	}
	next := mergeSecrets(cfg, map[string]any{"accessToken": m["accessToken"], "phoneNumberId": "100"})
	if next["accessToken"] != "EAAB123" {
		t.Fatalf("masked value must keep the saved secret: %v", next)
	}
}
