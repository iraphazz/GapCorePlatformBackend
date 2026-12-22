package crm

import (
	"context"
	"crypto/sha256"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

// Message is one line of a conversation.
type Message struct {
	ID          string    `json:"id"`
	Direction   string    `json:"direction"` // in | out
	Body        string    `json:"body"`
	Status      string    `json:"status"`
	Error       string    `json:"error,omitempty"`
	Author      string    `json:"author,omitempty"`
	Integration string    `json:"integration,omitempty"`
	SentAt      time.Time `json:"sentAt"`
	Channel     string    `json:"channel"`
	Subject     string    `json:"subject,omitempty"`
}

// MessageRow is what the store saves.
type MessageRow struct {
	CompanyID, IntegrationID, ContactID, Direction, ExternalID, Phone, Body, Status, AuthorID string
	At                                                                                        time.Time
}

// MessageStore keeps conversations. PgStore implements it.
type MessageStore interface {
	InsertMessage(ctx context.Context, m MessageRow, a Actor) (id string, inserted bool, err error)
	FinishMessage(ctx context.Context, id, status, externalID, errText string) error
	MessageStatus(ctx context.Context, integrationID, externalID, status string) error
	Messages(ctx context.Context, companyID, contactID string, limit int) ([]Message, error)
	ActiveWhatsApp(ctx context.Context, companyID string) ([]Integration, error)
	// LastConversationIntegration: the connection the contact last talked through.
	LastConversationIntegration(ctx context.Context, companyID, contactID string) (string, error)
	WahaSessionInUse(ctx context.Context, session, exceptCompanyID string) (bool, error)
}

// WhatsAppConfig is the platform's QR code server (WAHA).
type WhatsAppConfig struct {
	WahaURL, WahaAPIKey, WahaSession, WahaWebhookBase string
}

// WithWhatsApp enables the WhatsApp connections.
func (s *Service) WithWhatsApp(ms MessageStore, cfg WhatsAppConfig) *Service {
	s.msgs = ms
	s.waCfg = cfg
	if cfg.WahaURL != "" {
		s.waha = &wahaClient{base: cfg.WahaURL, key: cfg.WahaAPIKey, http: &http.Client{Timeout: 20 * time.Second}}
	}
	return s
}

// secrets are never sent back to the browser.
var secretKeys = []string{"accessToken", "appSecret", "sendHeaders"}

const masked = "••••••"

func maskConfig(c map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range c {
		out[k] = v
	}
	for _, k := range secretKeys {
		if s, _ := out[k].(string); s != "" {
			out[k] = masked + "guardado"
		}
	}
	return out
}

func mask(in Integration) Integration {
	in.Config = maskConfig(in.Config)
	return in
}

/* ── Criar e configurar ─────────────────────────────────────────────────── */

func (s *Service) cleanWhatsAppConfig(ctx context.Context, companyID string, c map[string]any) (map[string]any, error) {
	out := map[string]any{}
	provider := cfgStr(c, "provider")
	out["provider"] = provider
	create, ok := c["createDeal"].(bool)
	if !ok {
		create = true
	}
	out["createDeal"] = create
	for _, k := range []string{"stageId", "sourceId", "ownerId"} {
		if v := cfgStr(c, k); v != "" {
			if !IsID(v) {
				return nil, ErrInvalidRef
			}
			out[k] = v
		}
	}
	keep := func(keys ...string) {
		for _, k := range keys {
			if v := cfgStr(c, k); v != "" {
				out[k] = v
			}
		}
	}
	switch provider {
	case "waha":
		if s.waha == nil {
			return nil, &FieldError{"provider", "A conexão por QR code não está disponível neste servidor."}
		}
		session := s.waCfg.WahaSession
		if inUse, err := s.msgs.WahaSessionInUse(ctx, session, companyID); err != nil {
			return nil, err
		} else if inUse {
			return nil, &FieldError{"provider", "O WhatsApp por QR code deste servidor já está em uso por outra empresa. Use a API oficial ou a sua própria API."}
		}
		out["session"] = session
	case "meta":
		keep("phoneNumberId", "accessToken", "appSecret", "verifyToken", "businessId")
		if cfgStr(out, "phoneNumberId") == "" || cfgStr(out, "accessToken") == "" {
			return nil, &FieldError{"phoneNumberId", "Preencha o ID do número de telefone e o token de acesso da Meta."}
		}
		if cfgStr(out, "verifyToken") == "" {
			out["verifyToken"] = "gapcore_" + randomString(12)
		}
	case "custom":
		keep("sendUrl", "sendMethod", "sendHeaders", "sendBody", "inPhone", "inText", "inName", "preset")
		if u := cfgStr(out, "sendUrl"); u != "" {
			if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
				return nil, &FieldError{"sendUrl", "Cole o endereço completo, começando com https://"}
			}
		}
		if m := strings.ToUpper(cfgStr(out, "sendMethod")); m != "" && m != "POST" && m != "PUT" && m != "GET" {
			return nil, &FieldError{"sendMethod", "Use POST, PUT ou GET."}
		}
	default:
		return nil, &FieldError{"provider", "Escolha como conectar o WhatsApp."}
	}
	return out, nil
}

// mergeSecrets keeps saved secrets when the screen sends back the masked value.
func mergeSecrets(old, next map[string]any) map[string]any {
	for _, k := range secretKeys {
		if v, _ := next[k].(string); strings.HasPrefix(v, masked) {
			next[k] = old[k]
		}
	}
	return next
}

func (s *Service) createWhatsApp(ctx context.Context, u auth.User, n NewIntegration) (Created, error) {
	if s.msgs == nil {
		return Created{}, errNoIntegrations
	}
	cfg, err := s.cleanWhatsAppConfig(ctx, u.CompanyID, n.Config)
	if err != nil {
		return Created{}, err
	}
	// One server session per company: a second connection would take its messages.
	if cfgStr(cfg, "provider") == "waha" {
		list, err := s.ints.Integrations(ctx, u.CompanyID)
		if err != nil {
			return Created{}, err
		}
		for _, i := range list {
			if i.Kind == KindWhatsApp && cfgStr(i.Config, "provider") == "waha" {
				return Created{}, &FieldError{"provider", "Você já tem um WhatsApp por QR code. Abra essa conexão em “Suas conexões” para ver o QR code."}
			}
		}
	}
	token, hash := newToken()
	in := Integration{Kind: KindWhatsApp, Name: n.Name, Status: "active", Config: cfg, TokenHint: token[len(token)-4:]}
	created, err := s.ints.CreateIntegration(ctx, u.CompanyID, u.ID, in, hash)
	if err != nil {
		return Created{}, err
	}
	out := Created{Integration: mask(created)}
	switch cfgStr(cfg, "provider") {
	case "waha":
		// The platform's server: no link to show; WAHA calls us directly.
		if err := s.waha.ensureSession(ctx, cfgStr(cfg, "session"), s.waCfg.WahaWebhookBase+"/api/hooks/"+token); err != nil {
			s.log.WarnContext(ctx, "waha session", "err", err)
		}
	default:
		out.Link = s.hookBase() + token
	}
	return out, nil
}

/* ── Conexão por QR code ────────────────────────────────────────────────── */

func (s *Service) whatsapp(ctx context.Context, u auth.User, id string) (Integration, error) {
	if err := s.canManage(u); err != nil {
		return Integration{}, err
	}
	in, err := s.ints.Integration(ctx, u.CompanyID, id)
	if err != nil {
		return in, err
	}
	if in.Kind != KindWhatsApp {
		return in, ErrNotFound
	}
	return in, nil
}

// WhatsAppState: QR code to scan, connected number, or "configured" for APIs.
func (s *Service) WhatsAppState(ctx context.Context, u auth.User, id string) (WAState, error) {
	in, err := s.whatsapp(ctx, u, id)
	if err != nil {
		return WAState{}, err
	}
	if cfgStr(in.Config, "provider") != "waha" {
		return WAState{State: "configured"}, nil
	}
	if s.waha == nil {
		return WAState{State: "error", Message: "Servidor de QR code indisponível."}, nil
	}
	return s.waha.state(ctx, cfgStr(in.Config, "session")), nil
}

// ConnectWhatsApp (re)starts the QR session with a fresh webhook link.
func (s *Service) ConnectWhatsApp(ctx context.Context, u auth.User, id string) (WAState, error) {
	in, err := s.whatsapp(ctx, u, id)
	if err != nil {
		return WAState{}, err
	}
	if cfgStr(in.Config, "provider") != "waha" || s.waha == nil {
		return WAState{State: "configured"}, nil
	}
	token, hash := newToken()
	if err := s.ints.SetIntegrationToken(ctx, u.CompanyID, id, hash, token[len(token)-4:]); err != nil {
		return WAState{}, err
	}
	if err := s.waha.ensureSession(ctx, cfgStr(in.Config, "session"), s.waCfg.WahaWebhookBase+"/api/hooks/"+token); err != nil {
		s.log.WarnContext(ctx, "waha connect", "err", err)
		return WAState{State: "error", Message: "Não conseguimos iniciar a conexão. Tente de novo em instantes."}, nil
	}
	return s.waha.state(ctx, cfgStr(in.Config, "session")), nil
}

func (s *Service) LogoutWhatsApp(ctx context.Context, u auth.User, id string) error {
	in, err := s.whatsapp(ctx, u, id)
	if err != nil {
		return err
	}
	if cfgStr(in.Config, "provider") == "waha" && s.waha != nil {
		return s.waha.logout(ctx, cfgStr(in.Config, "session"))
	}
	return nil
}

// TestWhatsApp sends a message to a number the person typed.
func (s *Service) TestWhatsApp(ctx context.Context, u auth.User, id, phone, text string) (Delivery, error) {
	in, err := s.whatsapp(ctx, u, id)
	if err != nil {
		return Delivery{}, err
	}
	p, ok := NormalizePhone(phone)
	if !ok || p == "" {
		return Delivery{}, &FieldError{"phone", "Digite um número com DDD."}
	}
	if strings.TrimSpace(text) == "" {
		text = "Teste do GapCore CRM ✅"
	}
	if _, err := s.providerSend(ctx, in, p, "", text); err != nil {
		_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: u.CompanyID, IntegrationID: in.ID, Direction: "out", OK: false, Summary: "Teste falhou: " + errText(err)})
		return Delivery{OK: false, Error: sendErrText(err)}, nil
	}
	_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: u.CompanyID, IntegrationID: in.ID, Direction: "out", OK: true, Sent: 1, Summary: "Mensagem de teste enviada"})
	return Delivery{OK: true}, nil
}

func sendErrText(err error) string {
	if se, ok := err.(*SendError); ok {
		return se.Message
	}
	return "Não foi possível enviar."
}

func (s *Service) providerSend(ctx context.Context, in Integration, phone, name, text string) (string, error) {
	switch cfgStr(in.Config, "provider") {
	case "waha":
		if s.waha == nil {
			return "", &SendError{"Servidor de QR code indisponível."}
		}
		return s.waha.send(ctx, cfgStr(in.Config, "session"), phone, text)
	case "meta":
		return s.metaSend(ctx, in.Config, phone, text)
	case "custom":
		return s.customSend(ctx, in.Config, phone, name, text)
	}
	return "", errWhatsAppConfig
}

/* ── Receber ────────────────────────────────────────────────────────────── */

// VerifyHook answers Meta's webhook check (GET with hub.challenge).
func (s *Service) VerifyHook(ctx context.Context, token, mode, verify, challenge string) (string, error) {
	if s.ints == nil || mode != "subscribe" {
		return "", ErrNotFound
	}
	sum := sha256.Sum256([]byte(token))
	in, err := s.ints.IntegrationByToken(ctx, sum[:])
	if err != nil {
		return "", err
	}
	if in.Kind == KindMetaLeads {
		return s.verifyMetaLeads(ctx, in, verify, challenge)
	}
	if in.Kind != KindWhatsApp || cfgStr(in.Config, "verifyToken") == "" || cfgStr(in.Config, "verifyToken") != verify {
		return "", ErrForbidden
	}
	_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: true, Summary: "A Meta confirmou o link (webhook verificado)"})
	return challenge, nil
}

func (s *Service) receiveWhatsApp(ctx context.Context, in Integration, contentType string, header http.Header, body []byte) (HookResult, error) {
	var msgs []InboundMessage
	var err error
	switch cfgStr(in.Config, "provider") {
	case "waha":
		msgs, err = parseWAHA(body)
	case "meta":
		msgs, err = parseMeta(body, header, cfgStr(in.Config, "appSecret"))
	default:
		msgs, err = parseCustom(contentType, body, in.Config)
		if err == nil && len(msgs) == 0 {
			flat, _ := ParsePayload(contentType, body)
			entry := LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: false,
				Summary: "Chegou algo, mas não achamos telefone e texto da mensagem — ajuste os campos na conexão"}
			if len(flat) > 0 {
				entry.Sample = flat[0]
			}
			_ = s.ints.LogIntegration(ctx, entry)
			return HookResult{Results: []IntakeResult{}}, nil
		}
	}
	if err != nil {
		return HookResult{}, err
	}
	res := HookResult{Results: []IntakeResult{}}
	opts := in.intakeOptions()
	for _, m := range msgs {
		if m.Status != "" {
			_ = s.msgs.MessageStatus(ctx, in.ID, m.ExternalID, m.Status)
			continue
		}
		if utf8.RuneCountInString(m.Text) > 20000 {
			m.Text = string([]rune(m.Text)[:20000])
		}
		name := m.Name
		if name == "" || m.FromMe {
			name = "+" + toWhatsApp(m.Phone)
		}
		// The client: found by phone, or created. A new client who wrote first
		// can also get a negotiation.
		o := opts
		o.CreateDeal = false
		r, err := s.Intake(ctx, in.CompanyID, o, Record{Name: name, Phone: m.Phone})
		if err != nil {
			res.Errors = append(res.Errors, errText(err))
			continue
		}
		if r.ContactCreated && !m.FromMe && opts.CreateDeal {
			o.CreateDeal = true
			if r2, err := s.Intake(ctx, in.CompanyID, o, Record{Name: name, Phone: m.Phone, Title: "Conversa no WhatsApp"}); err == nil {
				r.DealID, r.DealCreated = r2.DealID, r2.DealCreated
			}
		}
		dir, status := "in", "received"
		if m.FromMe {
			dir, status = "out", "sent"
		}
		if cl, ok := s.msgs.(interface {
			ClaimOutgoing(ctx context.Context, integrationID, contactID, body, externalID string) (bool, error)
		}); ok && m.FromMe {
			if claimed, err := cl.ClaimOutgoing(ctx, in.ID, r.ContactID, m.Text, m.ExternalID); err == nil && claimed {
				continue // the echo of a message sent from the CRM
			}
		}
		_, inserted, err := s.msgs.InsertMessage(ctx, MessageRow{
			CompanyID: in.CompanyID, IntegrationID: in.ID, ContactID: r.ContactID, Direction: dir,
			ExternalID: m.ExternalID, Phone: m.Phone, Body: m.Text, Status: status, At: m.At,
		}, Actor{Name: in.Name, Integration: "int:" + in.ID})
		if err != nil {
			return res, err
		}
		if !inserted {
			continue // the provider delivered the same message twice
		}
		res.Received++
		res.Results = append(res.Results, r)
		summary := "Mensagem de " + r.ContactName + ": " + truncate(m.Text, 80)
		if m.FromMe {
			summary = "Você (pelo celular) para " + r.ContactName + ": " + truncate(m.Text, 80)
		}
		if r.ContactCreated {
			summary += " · contato novo"
		}
		if r.DealCreated {
			summary += " · negociação criada"
		}
		_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: true, Received: 1, Summary: summary})
	}
	return res, nil
}

/* ── Conversa no CRM ────────────────────────────────────────────────────── */

// Conversation is a contact's messages plus whether WhatsApp can send.
type Conversation struct {
	Messages []Message `json:"messages"`
	CanSend  bool      `json:"canSend"`
	Phone    string    `json:"phone"`
	CanEmail bool      `json:"canEmail"`
	Email    string    `json:"email"`
	// With: the conversation is another seller's, so it stays hidden.
	With string `json:"with,omitempty"`
}

// conversationWith: for a seller, the name of the colleague who has this
// contact's conversation ("" = theirs, nobody's, or the viewer sees all).
func (s *Service) conversationWith(ctx context.Context, u auth.User, contactID string) (string, error) {
	if seesAll(u) || s.pg == nil {
		return "", nil
	}
	id, name, err := s.pg.ConversationOwner(ctx, u.CompanyID, contactID)
	if err != nil || id == "" || id == u.ID {
		return "", err
	}
	return firstNonEmpty(name, "outra pessoa"), nil
}

func (s *Service) Conversation(ctx context.Context, u auth.User, contactID string) (Conversation, error) {
	c, err := s.store.Contact(ctx, u.CompanyID, contactID)
	if err != nil {
		return Conversation{}, err
	}
	conv := Conversation{Messages: []Message{}, Phone: c.Phone, Email: c.Email, CanEmail: c.Email != "" && s.mailer != nil && s.mailer.Enabled()}
	if s.msgs == nil {
		return conv, nil
	}
	if conv.With, err = s.conversationWith(ctx, u, contactID); err != nil || conv.With != "" {
		conv.CanEmail = false
		return conv, err
	}
	if conv.Messages, err = s.msgs.Messages(ctx, u.CompanyID, contactID, 300); err != nil {
		return conv, err
	}
	active, err := s.msgs.ActiveWhatsApp(ctx, u.CompanyID)
	conv.CanSend = err == nil && len(active) > 0 && c.Phone != ""
	return conv, err
}

// SendMessage sends from the CRM through the company's WhatsApp connection.
func (s *Service) SendMessage(ctx context.Context, u auth.User, contactID, text string) (Message, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Message{}, &FieldError{"text", "Escreva a mensagem."}
	}
	if utf8.RuneCountInString(text) > 4000 {
		return Message{}, &FieldError{"text", "A mensagem ficou longa demais (até 4.000 caracteres)."}
	}
	if s.msgs == nil {
		return Message{}, errNoIntegrations
	}
	c, err := s.store.Contact(ctx, u.CompanyID, contactID)
	if err != nil {
		return Message{}, err
	}
	if c.Phone == "" {
		return Message{}, &FieldError{"text", "Este contato não tem telefone cadastrado."}
	}
	if with, err := s.conversationWith(ctx, u, c.ID); err != nil {
		return Message{}, err
	} else if with != "" {
		return Message{}, &FieldError{"text", "Esta conversa está com " + with + "."}
	}
	m, err := s.deliverWhatsApp(ctx, u.CompanyID, actorOf(u), u.ID, c, text)
	if err != nil {
		return Message{}, err
	}
	// Whoever answers a conversation nobody had takes it.
	if s.pg != nil && m.Status != "failed" {
		if owner, _, err := s.pg.ConversationOwner(ctx, u.CompanyID, c.ID); err == nil && owner == "" {
			if err := s.pg.AssignConversation(ctx, u.CompanyID, actorOf(u), c.ID, u.ID); err != nil {
				s.log.WarnContext(ctx, "assign conversation", "err", err)
			}
		}
	}
	return m, nil
}

// deliverWhatsApp stores and sends one message to a contact, through the
// connection the client last used (else the first active one). A provider
// refusal comes back as a message with status "failed", not as an error.
func (s *Service) deliverWhatsApp(ctx context.Context, companyID string, a Actor, authorID string, c Contact, text string) (Message, error) {
	active, err := s.msgs.ActiveWhatsApp(ctx, companyID)
	if err != nil {
		return Message{}, err
	}
	if len(active) == 0 {
		return Message{}, &FieldError{"text", "Conecte o WhatsApp na aba Integrações para enviar daqui."}
	}
	in := active[0]
	if last, err := s.msgs.LastConversationIntegration(ctx, companyID, c.ID); err == nil && last != "" {
		for _, x := range active {
			if x.ID == last {
				in = x
			}
		}
	}
	id, _, err := s.msgs.InsertMessage(ctx, MessageRow{
		CompanyID: companyID, IntegrationID: in.ID, ContactID: c.ID, Direction: "out",
		Phone: c.Phone, Body: text, Status: "sending", AuthorID: authorID, At: time.Now(),
	}, a)
	if err != nil {
		return Message{}, err
	}
	ext, sendErr := s.providerSend(ctx, in, c.Phone, c.Name, text)
	status, msg := "sent", ""
	if sendErr != nil {
		status, msg = "failed", sendErrText(sendErr)
	}
	if err := s.msgs.FinishMessage(ctx, id, status, ext, msg); err != nil {
		return Message{}, err
	}
	_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: companyID, IntegrationID: in.ID, Direction: "out", OK: sendErr == nil, Sent: boolInt(sendErr == nil),
		Summary: firstNonEmpty(map[bool]string{true: "", false: "Falhou: " + msg}[sendErr == nil], a.Name+" para "+c.Name+": "+truncate(text, 80))})
	return Message{ID: id, Direction: "out", Body: text, Status: status, Error: msg, Author: a.Name, Integration: in.Name, SentAt: time.Now()}, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
