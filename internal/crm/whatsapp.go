package crm

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// WhatsApp connects through one of three providers, chosen on screen:
//
//	waha   — "Rápido, com QR code": the WAHA server the platform runs
//	meta   — "Oficial da Meta": WhatsApp Cloud API
//	custom — "Minha própria API": Evolution, Z-API, Twilio or anything that
//	         can POST incoming messages to a link and accept an HTTP request
//	         to send one
//
// All three turn into the same InboundMessage, so contacts, deals and the
// conversation work the same way whatever is behind them.
const KindWhatsApp = "whatsapp"

// InboundMessage is a message (or a delivery update) from any provider.
type InboundMessage struct {
	ExternalID string
	Phone      string // the client's number, digits only
	Name       string // profile name, when the provider sends it
	Text       string
	FromMe     bool   // sent from the company's phone itself
	Status     string // delivery update only: sent | delivered | read | failed
	At         time.Time
}

var errWhatsAppConfig = errors.New("whatsapp not configured")

// SendError is a provider refusal explained for people.
type SendError struct{ Message string }

func (e *SendError) Error() string { return e.Message }

func cfgStr(c map[string]any, k string) string {
	v, _ := c[k].(string)
	return strings.TrimSpace(v)
}

// waPhone: "5511988887777@c.us" / "whatsapp:+55 11 9…" → digits; groups and
// broadcasts are not people and return "".
func waPhone(s string) string {
	s = strings.TrimSpace(s)
	for _, skip := range []string{"@g.us", "@broadcast", "@newsletter", "@lid"} {
		if strings.Contains(s, skip) {
			return ""
		}
	}
	if i := strings.IndexByte(s, '@'); i >= 0 {
		s = s[:i]
	}
	if rest, ok := strings.CutPrefix(strings.ToLower(s), "whatsapp:"); ok {
		s = rest // Twilio: "whatsapp:+55…"
	} else if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i] // "5511…:12" — device suffix
	}
	d, ok := NormalizePhone(s)
	if !ok {
		return ""
	}
	return d
}

// toWhatsApp: the number to send to, with Brazil's country code when missing.
func toWhatsApp(phone string) string {
	d := Digits(phone)
	if len(d) <= 11 {
		return "55" + d
	}
	return d
}

func unixTime(s string) time.Time {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n > 1e12 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	return time.Now()
}

/* ── WAHA (QR code) ─────────────────────────────────────────────────────── */

type wahaClient struct {
	base, key string
	http      *http.Client
}

func (w *wahaClient) call(ctx context.Context, method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, w.base+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if w.key != "" {
		req.Header.Set("X-Api-Key", w.key)
	}
	res, err := w.http.Do(req)
	if err != nil {
		return 0, &SendError{"O servidor do WhatsApp (QR code) não respondeu."}
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if out != nil && len(data) > 0 {
		_ = json.Unmarshal(data, out)
	}
	if res.StatusCode >= 400 {
		return res.StatusCode, fmt.Errorf("waha %s %s: %d %s", method, path, res.StatusCode, truncate(string(data), 300))
	}
	return res.StatusCode, nil
}

// WAState is what the "Conectar" screen shows.
type WAState struct {
	State   string `json:"state"` // qr | connecting | connected | disconnected | configured | error
	QR      string `json:"qr,omitempty"`
	Account string `json:"account,omitempty"`
	Name    string `json:"name,omitempty"`
	Message string `json:"message,omitempty"`
}

func (w *wahaClient) ensureSession(ctx context.Context, session, webhook string) error {
	cfg := map[string]any{"webhooks": []any{map[string]any{"url": webhook, "events": []string{"message.any", "message.ack"}}}}
	var cur map[string]any
	code, err := w.call(ctx, http.MethodGet, "/api/sessions/"+session, nil, &cur)
	if code == http.StatusNotFound {
		_, err = w.call(ctx, http.MethodPost, "/api/sessions", map[string]any{"name": session, "start": true, "config": cfg}, nil)
		return err
	}
	if err != nil {
		return err
	}
	if _, err := w.call(ctx, http.MethodPut, "/api/sessions/"+session, map[string]any{"name": session, "config": cfg}, nil); err != nil {
		return err
	}
	if st, _ := cur["status"].(string); st == "STOPPED" || st == "FAILED" {
		_, err = w.call(ctx, http.MethodPost, "/api/sessions/"+session+"/start", nil, nil)
	}
	return err
}

func (w *wahaClient) state(ctx context.Context, session string) WAState {
	var cur struct {
		Status string `json:"status"`
		Me     *struct {
			ID       string `json:"id"`
			PushName string `json:"pushName"`
		} `json:"me"`
	}
	code, err := w.call(ctx, http.MethodGet, "/api/sessions/"+session, nil, &cur)
	if code == http.StatusNotFound {
		return WAState{State: "disconnected"}
	}
	if err != nil {
		return WAState{State: "error", Message: "Não conseguimos falar com o servidor do WhatsApp."}
	}
	switch cur.Status {
	case "WORKING":
		s := WAState{State: "connected"}
		if cur.Me != nil {
			s.Account, s.Name = waPhone(cur.Me.ID), cur.Me.PushName
		}
		return s
	case "SCAN_QR_CODE":
		var qr struct {
			Mimetype string `json:"mimetype"`
			Data     string `json:"data"`
		}
		if _, err := w.call(ctx, http.MethodGet, "/api/"+session+"/auth/qr?format=image", nil, &qr); err == nil && qr.Data != "" {
			mt := qr.Mimetype
			if mt == "" {
				mt = "image/png"
			}
			return WAState{State: "qr", QR: "data:" + mt + ";base64," + qr.Data}
		}
		return WAState{State: "connecting"}
	case "STARTING":
		return WAState{State: "connecting"}
	case "FAILED":
		return WAState{State: "error", Message: "A conexão caiu. Clique em “Conectar” para gerar um novo QR code."}
	}
	return WAState{State: "disconnected"}
}

func (w *wahaClient) logout(ctx context.Context, session string) error {
	_, err := w.call(ctx, http.MethodPost, "/api/sessions/"+session+"/logout", nil, nil)
	return err
}

func (w *wahaClient) send(ctx context.Context, session, to, text string) (string, error) {
	var out any
	_, err := w.call(ctx, http.MethodPost, "/api/sendText", map[string]any{"session": session, "chatId": toWhatsApp(to) + "@c.us", "text": text}, &out)
	if err != nil {
		var se *SendError
		if errors.As(err, &se) {
			return "", err
		}
		return "", &SendError{"O WhatsApp não aceitou a mensagem. Confira se o número está conectado e se o telefone do cliente tem WhatsApp."}
	}
	return findID(out), nil
}

func parseWAHA(body []byte) ([]InboundMessage, error) {
	var ev struct {
		Event   string         `json:"event"`
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return nil, ErrBadPayload
	}
	p := ev.Payload
	str := func(k string) string { return scalar(p[k]) }
	switch ev.Event {
	case "message", "message.any":
		fromMe, _ := p["fromMe"].(bool)
		phone := waPhone(str("from"))
		if fromMe {
			phone = waPhone(str("to"))
		}
		if phone == "" {
			return nil, nil
		}
		name := ""
		if d, ok := p["_data"].(map[string]any); ok {
			name = scalar(d["notifyName"])
			if name == "" {
				name = scalar(d["pushName"])
			}
		}
		text := str("body")
		if text == "" {
			if hasMedia, _ := p["hasMedia"].(bool); hasMedia {
				text = "📎 Mídia (foto, áudio ou arquivo) — abra no WhatsApp para ver"
			}
		}
		if text == "" {
			return nil, nil
		}
		return []InboundMessage{{ExternalID: messageID(p["id"]), Phone: phone, Name: name, Text: text, FromMe: fromMe, At: unixTime(str("timestamp"))}}, nil
	case "message.ack":
		status := map[string]string{"1": "sent", "2": "delivered", "3": "read", "4": "read", "-1": "failed"}[str("ack")]
		if status == "" {
			return nil, nil
		}
		return []InboundMessage{{ExternalID: messageID(p["id"]), Status: status}}, nil
	}
	return nil, nil
}

func messageID(v any) string {
	if m, ok := v.(map[string]any); ok {
		return scalar(m["_serialized"])
	}
	return scalar(v)
}

// findID digs a message id out of a provider's JSON answer.
func findID(v any) string {
	flat := Flatten(map[string]any{"r": v})
	for _, k := range []string{"r.id._serialized", "r.key.id", "r.messages.0.id", "r.messageId", "r.messageid", "r.sid", "r.id", "r.data.key.id", "r.data.id"} {
		if s := flat[k]; s != "" {
			return s
		}
	}
	return ""
}

/* ── Meta (WhatsApp Cloud API) ──────────────────────────────────────────── */

const metaGraph = "https://graph.facebook.com/v21.0/"

func (s *Service) metaSend(ctx context.Context, cfg map[string]any, to, text string) (string, error) {
	phoneID, token := cfgStr(cfg, "phoneNumberId"), cfgStr(cfg, "accessToken")
	if phoneID == "" || token == "" {
		return "", &SendError{"Falta o ID do número ou o token da Meta nas configurações."}
	}
	body, _ := json.Marshal(map[string]any{"messaging_product": "whatsapp", "to": toWhatsApp(to), "type": "text", "text": map[string]any{"body": text}})
	status, resp, err := s.sender.do(ctx, http.MethodPost, metaGraph+phoneID+"/messages",
		map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"}, body)
	if err != nil {
		return "", &SendError{"Não foi possível falar com a Meta agora."}
	}
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		Error *struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(resp, &out)
	if status >= 300 || out.Error != nil {
		if out.Error != nil {
			switch out.Error.Code {
			case 131047, 131026:
				return "", &SendError{"A Meta só deixa mandar mensagem livre até 24 h depois da última mensagem do cliente. Peça para ele mandar um “oi” ou use um modelo aprovado."}
			case 190:
				return "", &SendError{"O token da Meta expirou ou é inválido. Gere um novo e atualize a conexão."}
			}
			return "", &SendError{"A Meta recusou: " + out.Error.Message}
		}
		return "", &SendError{fmt.Sprintf("A Meta respondeu com erro %d.", status)}
	}
	if len(out.Messages) > 0 {
		return out.Messages[0].ID, nil
	}
	return "", nil
}

func parseMeta(body []byte, header http.Header, appSecret string) ([]InboundMessage, error) {
	if appSecret != "" {
		mac := hmac.New(sha256.New, []byte(appSecret))
		mac.Write(body)
		want := "sha256=" + hmacHex(mac.Sum(nil))
		if !hmac.Equal([]byte(want), []byte(header.Get("X-Hub-Signature-256"))) {
			return nil, ErrForbidden
		}
	}
	var p struct {
		Entry []struct {
			Changes []struct {
				Value struct {
					Contacts []struct {
						WaID    string `json:"wa_id"`
						Profile struct {
							Name string `json:"name"`
						} `json:"profile"`
					} `json:"contacts"`
					Messages []struct {
						From      string `json:"from"`
						ID        string `json:"id"`
						Timestamp string `json:"timestamp"`
						Type      string `json:"type"`
						Text      struct {
							Body string `json:"body"`
						} `json:"text"`
						Button struct {
							Text string `json:"text"`
						} `json:"button"`
						Interactive map[string]any `json:"interactive"`
						Image       *struct {
							Caption string `json:"caption"`
						} `json:"image"`
					} `json:"messages"`
					Statuses []struct {
						ID     string `json:"id"`
						Status string `json:"status"`
					} `json:"statuses"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, ErrBadPayload
	}
	var out []InboundMessage
	for _, e := range p.Entry {
		for _, c := range e.Changes {
			names := map[string]string{}
			for _, ct := range c.Value.Contacts {
				names[ct.WaID] = ct.Profile.Name
			}
			for _, m := range c.Value.Messages {
				text := m.Text.Body
				switch {
				case text != "":
				case m.Button.Text != "":
					text = m.Button.Text
				case m.Image != nil && m.Image.Caption != "":
					text = "📷 " + m.Image.Caption
				case m.Interactive != nil:
					flat := Flatten(m.Interactive)
					text = firstNonEmpty(flat["button_reply.title"], flat["list_reply.title"], "Resposta interativa")
				default:
					text = "📎 Mídia (" + m.Type + ") — abra no WhatsApp para ver"
				}
				if ph := waPhone(m.From); ph != "" {
					out = append(out, InboundMessage{ExternalID: m.ID, Phone: ph, Name: names[m.From], Text: text, At: unixTime(m.Timestamp)})
				}
			}
			for _, st := range c.Value.Statuses {
				if st.Status == "sent" || st.Status == "delivered" || st.Status == "read" || st.Status == "failed" {
					out = append(out, InboundMessage{ExternalID: st.ID, Status: st.Status})
				}
			}
		}
	}
	return out, nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

/* ── Minha própria API ──────────────────────────────────────────────────── */

// Field names used by the usual gateways (Evolution, Z-API, Twilio, UltraMsg,
// Wppconnect…), matched on the last segment of the flattened path.
var (
	waPhoneKeys = []string{"remotejid", "from", "phone", "sender", "number", "waid", "chatid", "telefone", "celular", "whatsapp", "author"}
	waTextKeys  = []string{"conversation", "body", "text", "message", "content", "caption", "mensagem", "texto"}
	waNameKeys  = []string{"pushname", "notifyname", "sendername", "profilename", "name", "nome", "chatname"}
	waIDKeys    = []string{"messageid", "messagesid", "id"}
)

func pick(flat map[string]string, path string, keys []string) (string, string) {
	if path != "" {
		return flat[path], path
	}
	paths := make([]string, 0, len(flat))
	for k := range flat {
		paths = append(paths, k)
	}
	sort.Strings(paths) // deterministic, shallow paths first within ties
	sort.SliceStable(paths, func(i, j int) bool { return strings.Count(paths[i], ".") < strings.Count(paths[j], ".") })
	for _, want := range keys {
		for _, k := range paths {
			seg := k[strings.LastIndex(k, ".")+1:]
			if NormalizeKey(seg) == want && flat[k] != "" {
				return flat[k], k
			}
		}
	}
	return "", ""
}

func parseCustom(contentType string, body []byte, cfg map[string]any) ([]InboundMessage, error) {
	recs, err := ParsePayload(contentType, body)
	if err != nil {
		return nil, ErrBadPayload
	}
	var out []InboundMessage
	for _, flat := range recs {
		rawPhone, _ := pick(flat, cfgStr(cfg, "inPhone"), waPhoneKeys)
		text, textKey := pick(flat, cfgStr(cfg, "inText"), waTextKeys)
		name, _ := pick(flat, cfgStr(cfg, "inName"), waNameKeys)
		// Prefer an id next to the message (Evolution: data.key.id).
		id := flat["data.key.id"]
		if id == "" {
			id, _ = pick(flat, "", waIDKeys)
		}
		fromMe := false
		for k, v := range flat {
			if NormalizeKey(k[strings.LastIndex(k, ".")+1:]) == "fromme" && (v == "sim" || v == "true") {
				fromMe = true
			}
		}
		phone := waPhone(rawPhone)
		if phone == "" || text == "" || textKey == "" {
			continue
		}
		out = append(out, InboundMessage{ExternalID: id, Phone: phone, Name: name, Text: text, FromMe: fromMe, At: time.Now()})
	}
	return out, nil
}

// customSend fills the template the company wrote and calls their API.
func (s *Service) customSend(ctx context.Context, cfg map[string]any, to, name, text string) (string, error) {
	target := cfgStr(cfg, "sendUrl")
	if target == "" {
		return "", &SendError{"Falta o endereço de envio nas configurações desta conexão."}
	}
	method := strings.ToUpper(cfgStr(cfg, "sendMethod"))
	if method == "" {
		method = http.MethodPost
	}
	tpl := cfgStr(cfg, "sendBody")
	if tpl == "" {
		tpl = `{"phone":"{{telefone}}","message":"{{mensagem}}"}`
	}
	esc := func(v string) string {
		if strings.HasPrefix(strings.TrimSpace(tpl), "{") || strings.HasPrefix(strings.TrimSpace(tpl), "[") {
			b, _ := json.Marshal(v)
			return string(b[1 : len(b)-1])
		}
		return v
	}
	phone := toWhatsApp(to)
	body := strings.NewReplacer(
		"{{telefone}}", esc(phone), "{{phone}}", esc(phone),
		"{{mensagem}}", esc(text), "{{message}}", esc(text),
		"{{nome}}", esc(name), "{{name}}", esc(name),
	).Replace(tpl)
	headers := map[string]string{}
	for _, line := range strings.Split(cfgStr(cfg, "sendHeaders"), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) != "" {
			headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if _, ok := headers["Content-Type"]; !ok {
		if strings.HasPrefix(strings.TrimSpace(body), "{") || strings.HasPrefix(strings.TrimSpace(body), "[") {
			headers["Content-Type"] = "application/json"
		} else {
			headers["Content-Type"] = "application/x-www-form-urlencoded"
		}
	}
	status, resp, err := s.sender.do(ctx, method, target, headers, []byte(body))
	if err != nil {
		if errors.Is(err, errPrivateTarget) {
			return "", &SendError{"Esse endereço é de rede interna e não é permitido."}
		}
		return "", &SendError{"Não foi possível conectar ao endereço de envio."}
	}
	if status >= 300 {
		return "", &SendError{fmt.Sprintf("Sua API respondeu com erro %d: %s", status, truncate(string(resp), 160))}
	}
	var out any
	if json.Unmarshal(resp, &out) == nil {
		return findID(out), nil
	}
	return "", nil
}

// do is a raw request through the guarded client (custom APIs, Meta).
func (s *sender) do(ctx context.Context, method, target string, headers map[string]string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", "GapCore/1.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, data, nil
}
