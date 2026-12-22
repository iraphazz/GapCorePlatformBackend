package crm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

// Kinds of integration in the catalog that work today.
const (
	KindWebhookIn  = "webhook_in"  // "Receber dados por link": forms, sites, Zapier/Make/n8n, any API
	KindWebhookOut = "webhook_out" // "Avisar outro sistema": we POST each CRM event to a URL
	KindImport     = "import"      // "Planilha ou outro CRM": CSV / pasted cells
	KindReceita    = "receita"     // auto-fill companies by CNPJ (on by default)
)

// Events an outgoing integration can subscribe to, with the label people see.
var OutEvents = []struct {
	Type, Label string
	Default     bool
}{
	{"deal.created", "Entrou uma negociação nova", true},
	{"deal.stage_changed", "Uma negociação mudou de etapa", true},
	{"deal.won", "Uma venda foi marcada", true},
	{"deal.lost", "Uma perda foi marcada", true},
	{"deal.reopened", "Uma negociação foi reaberta", false},
	{"deal.updated", "Uma negociação foi alterada", false},
	{"contact.created", "Entrou um contato novo", true},
	{"contact.updated", "Um contato foi alterado", false},
	{"organization.created", "Entrou uma empresa nova", true},
	{"note.created", "Foi feita uma anotação", false},
	{"task.created", "Foi agendada uma tarefa", false},
	{"task.completed", "Uma tarefa foi concluída", false},
	{"message.received", "Chegou uma mensagem no WhatsApp", false},
	{"message.sent", "Foi enviada uma mensagem no WhatsApp", false},
}

type Integration struct {
	ID            string            `json:"id"`
	Kind          string            `json:"kind"`
	Name          string            `json:"name"`
	Status        string            `json:"status"` // active | paused
	Config        map[string]any    `json:"config"`
	TokenHint     string            `json:"tokenHint,omitempty"`
	SigningSecret string            `json:"signingSecret,omitempty"`
	Received      int64             `json:"received"`
	Sent          int64             `json:"sent"`
	Failures      int               `json:"failures"`
	LastEventAt   *time.Time        `json:"lastEventAt"`
	LastError     string            `json:"lastError,omitempty"`
	LastSample    map[string]string `json:"lastSample,omitempty"`
	CreatedAt     time.Time         `json:"createdAt"`
	CreatedBy     string            `json:"-"`
	CompanyID     string            `json:"-"`
	Cursor        int64             `json:"-"`
}

type IntegrationLog struct {
	ID        int64          `json:"id"`
	Direction string         `json:"direction"`
	OK        bool           `json:"ok"`
	Summary   string         `json:"summary"`
	Detail    map[string]any `json:"detail,omitempty"`
	CreatedAt time.Time      `json:"createdAt"`
}

// IntegrationStore keeps integrations and their logs. PgStore implements it.
type IntegrationStore interface {
	Integrations(ctx context.Context, companyID string) ([]Integration, error)
	Integration(ctx context.Context, companyID, id string) (Integration, error)
	IntegrationByToken(ctx context.Context, hash []byte) (Integration, error)
	CreateIntegration(ctx context.Context, companyID, userID string, in Integration, tokenHash []byte) (Integration, error)
	UpdateIntegration(ctx context.Context, companyID, id string, name, status *string, config map[string]any) (Integration, error)
	SetIntegrationToken(ctx context.Context, companyID, id string, hash []byte, hint string) error
	DeleteIntegration(ctx context.Context, companyID, id string) error
	EnsureBuiltin(ctx context.Context, companyID, kind, name string) (Integration, error)
	IntegrationLogs(ctx context.Context, companyID, id string, limit int) ([]IntegrationLog, error)
	LogIntegration(ctx context.Context, l LogEntry) error
	ReceitaEnabled(ctx context.Context, companyID string) (bool, error)
	MaxEventID(ctx context.Context, companyID string) (int64, error)

	// Outgoing delivery.
	DueWebhooks(ctx context.Context) ([]Integration, error)
	EventsAfter(ctx context.Context, companyID string, after int64, limit int) ([]OutEvent, error)
	Delivered(ctx context.Context, id string, cursor int64, sent int, ok bool) error
	DeliveryFailed(ctx context.Context, id, msg string, retryAt time.Time) error
}

// LogEntry is one line of "Últimos recebimentos / envios".
type LogEntry struct {
	CompanyID, IntegrationID, Direction, Summary string
	OK                                           bool
	Detail                                       map[string]any
	Sample                                       map[string]string // last payload, for the mapping screen
	Received, Sent                               int
}

// IntegrationConfig is what the service needs from the app config.
type IntegrationConfig struct {
	AppURL string
	// AllowPrivateTargets lets outgoing webhooks reach localhost / private
	// networks (development only).
	AllowPrivateTargets bool
}

// WithIntegrations enables the integrations hub.
func (s *Service) WithIntegrations(st IntegrationStore, cfg IntegrationConfig) *Service {
	s.ints = st
	s.intCfg = cfg
	s.sender = newSender(cfg.AllowPrivateTargets)
	return s
}

var (
	ErrForbidden      = errors.New("forbidden")
	ErrHookPaused     = errors.New("integration paused")
	ErrBadPayload     = errors.New("payload not understood")
	errNoIntegrations = errors.New("integrations not enabled")
)

func (s *Service) canManage(u auth.User) error {
	if s.ints == nil {
		return errNoIntegrations
	}
	if !seesAll(u) {
		return ErrForbidden
	}
	return nil
}

// receitaOn: auto-fill by CNPJ, on unless the company switched it off.
func (s *Service) receitaOn(ctx context.Context, companyID string) bool {
	if s.ints == nil {
		return true
	}
	on, err := s.ints.ReceitaEnabled(ctx, companyID)
	return err != nil || on
}

/* ── Central de integrações ─────────────────────────────────────────────── */

// Hub is the integrations screen: what is connected, and the catalog extras.
type Hub struct {
	Integrations []Integration `json:"integrations"`
	Receita      bool          `json:"receita"`
	HookBase     string        `json:"hookBase"` // the link prefix shown to people
	Waha         bool          `json:"waha"`     // WhatsApp by QR code available on this server
	Events       []EventOption `json:"events"`
	Targets      []Target      `json:"targets"`
}

type EventOption struct {
	Type    string `json:"type"`
	Label   string `json:"label"`
	Default bool   `json:"default"`
}

func (s *Service) Hub(ctx context.Context, u auth.User) (Hub, error) {
	if err := s.canManage(u); err != nil {
		return Hub{}, err
	}
	list, err := s.ints.Integrations(ctx, u.CompanyID)
	if err != nil {
		return Hub{}, err
	}
	for i := range list {
		list[i] = mask(list[i])
	}
	h := Hub{Integrations: list, Receita: s.receitaOn(ctx, u.CompanyID), HookBase: s.hookBase(), Targets: Targets, Waha: s.waha != nil}
	for _, e := range OutEvents {
		h.Events = append(h.Events, EventOption{e.Type, e.Label, e.Default})
	}
	return h, nil
}

func (s *Service) hookBase() string { return strings.TrimRight(s.intCfg.AppURL, "/") + "/api/hooks/" }

// NewIntegration is what the "conectar" assistants send.
type NewIntegration struct {
	Kind   string         `json:"kind"`
	Name   string         `json:"name"`
	Config map[string]any `json:"config"`
}

// Created carries the one-time secret shown right after creating.
type Created struct {
	Integration Integration `json:"integration"`
	Link        string      `json:"link,omitempty"` // webhook_in: shown only now
}

func (s *Service) CreateIntegration(ctx context.Context, u auth.User, n NewIntegration) (Created, error) {
	if err := s.canManage(u); err != nil {
		return Created{}, err
	}
	n.Name = collapse(n.Name)
	if n.Name == "" {
		return Created{}, &FieldError{"name", "Dê um nome para reconhecer esta conexão."}
	}
	if len([]rune(n.Name)) > 80 {
		return Created{}, &FieldError{"name", "Use até 80 caracteres."}
	}
	if n.Config == nil {
		n.Config = map[string]any{}
	}
	if n.Kind == KindWhatsApp {
		return s.createWhatsApp(ctx, u, n)
	}
	in := Integration{Kind: n.Kind, Name: n.Name, Status: "active"}
	var tokenHash []byte
	var link string
	switch n.Kind {
	case KindWebhookIn:
		cfg, err := cleanInConfig(n.Config)
		if err != nil {
			return Created{}, err
		}
		in.Config = cfg
		token, hash := newToken()
		tokenHash, in.TokenHint = hash, token[len(token)-4:]
		link = s.hookBase() + token
	case KindWebhookOut:
		cfg, err := s.cleanOutConfig(ctx, n.Config)
		if err != nil {
			return Created{}, err
		}
		in.Config = cfg
		in.SigningSecret = "whsec_" + randomString(24)
		if in.Cursor, err = s.ints.MaxEventID(ctx, u.CompanyID); err != nil {
			return Created{}, err
		}
	default:
		return s.createConnector(ctx, u, n)
	}
	created, err := s.ints.CreateIntegration(ctx, u.CompanyID, u.ID, in, tokenHash)
	return Created{Integration: created, Link: link}, err
}

// IntegrationChange: nil = keep. Config keys are merged.
type IntegrationChange struct {
	Name   *string        `json:"name"`
	Status *string        `json:"status"`
	Config map[string]any `json:"config"`
}

func (s *Service) UpdateIntegration(ctx context.Context, u auth.User, id string, c IntegrationChange) (Integration, error) {
	if err := s.canManage(u); err != nil {
		return Integration{}, err
	}
	cur, err := s.ints.Integration(ctx, u.CompanyID, id)
	if err != nil {
		return Integration{}, err
	}
	if c.Name != nil {
		n := collapse(*c.Name)
		if n == "" || len([]rune(n)) > 80 {
			return Integration{}, &FieldError{"name", "Dê um nome de até 80 caracteres."}
		}
		c.Name = &n
	}
	if c.Status != nil && *c.Status != "active" && *c.Status != "paused" {
		return Integration{}, &FieldError{"status", "Status inválido."}
	}
	if c.Config != nil {
		merged := map[string]any{}
		for k, v := range cur.Config {
			merged[k] = v
		}
		for k, v := range c.Config {
			merged[k] = v
		}
		switch cur.Kind {
		case KindWebhookIn:
			c.Config, err = cleanInConfig(merged)
		case KindWebhookOut:
			c.Config, err = s.cleanOutConfig(ctx, merged)
		case KindWhatsApp:
			merged["provider"] = cur.Config["provider"] // the way of connecting doesn't change
			c.Config, err = s.cleanWhatsAppConfig(ctx, u.CompanyID, mergeSecrets(cur.Config, merged))
		case KindMetaLeads, KindCalendar, KindSheet, KindNotesIn, KindEmailIn, KindSite:
			c.Config, err = s.cleanConnectorConfig(ctx, u, cur.Kind, merged, cur.Config)
		default:
			c.Config = merged
		}
		if err != nil {
			return Integration{}, err
		}
	}
	out, err := s.ints.UpdateIntegration(ctx, u.CompanyID, id, c.Name, c.Status, c.Config)
	return mask(out), err
}

// RotateLink makes a new link for a webhook_in; the old one stops working.
func (s *Service) RotateLink(ctx context.Context, u auth.User, id string) (Created, error) {
	if err := s.canManage(u); err != nil {
		return Created{}, err
	}
	in, err := s.ints.Integration(ctx, u.CompanyID, id)
	if err != nil {
		return Created{}, err
	}
	if !tokenKinds[in.Kind] && !(in.Kind == KindWhatsApp && cfgStr(in.Config, "provider") != "waha") {
		return Created{}, ErrNotFound
	}
	token, hash := newToken()
	if err := s.ints.SetIntegrationToken(ctx, u.CompanyID, id, hash, token[len(token)-4:]); err != nil {
		return Created{}, err
	}
	in.TokenHint = token[len(token)-4:]
	return Created{Integration: mask(in), Link: s.linkFor(in.Kind, token)}, nil
}

func (s *Service) DeleteIntegration(ctx context.Context, u auth.User, id string) error {
	if err := s.canManage(u); err != nil {
		return err
	}
	return s.ints.DeleteIntegration(ctx, u.CompanyID, id)
}

func (s *Service) IntegrationLogs(ctx context.Context, u auth.User, id string) ([]IntegrationLog, error) {
	if err := s.canManage(u); err != nil {
		return nil, err
	}
	if _, err := s.ints.Integration(ctx, u.CompanyID, id); err != nil {
		return nil, err
	}
	return s.ints.IntegrationLogs(ctx, u.CompanyID, id, 30)
}

func (s *Service) SetReceita(ctx context.Context, u auth.User, on bool) error {
	if err := s.canManage(u); err != nil {
		return err
	}
	in, err := s.ints.EnsureBuiltin(ctx, u.CompanyID, KindReceita, "Receita Federal")
	if err != nil {
		return err
	}
	st := "paused"
	if on {
		st = "active"
	}
	_, err = s.ints.UpdateIntegration(ctx, u.CompanyID, in.ID, nil, &st, nil)
	return err
}

/* ── Receber por link (público) ─────────────────────────────────────────── */

// HookResult is the answer to whoever posted to the link.
type HookResult struct {
	Received int            `json:"received"`
	Results  []IntakeResult `json:"results"`
	Errors   []string       `json:"errors,omitempty"`
}

// testHookHeader marks a sample sent by the "Enviar um teste" button. It is
// processed like any other post, but it only proves GapCore's side works, so
// it is logged as a test and does not count as received: the connection keeps
// showing "Aguardando" until something real (Facebook, Zapier…) arrives.
const testHookHeader = "X-GapCore-Test"

type testHookKey struct{}

func withTestHook(ctx context.Context) context.Context {
	return context.WithValue(ctx, testHookKey{}, true)
}

func isTestHook(ctx context.Context) bool { v, _ := ctx.Value(testHookKey{}).(bool); return v }

// ReceiveHook handles a POST to /api/hooks/{token}: no session, the link's
// secret token identifies the company and the integration.
func (s *Service) ReceiveHook(ctx context.Context, token, contentType string, header http.Header, body []byte) (HookResult, error) {
	if s.ints == nil || len(token) < 20 || len(token) > 100 {
		return HookResult{}, ErrNotFound
	}
	sum := sha256.Sum256([]byte(token))
	in, err := s.ints.IntegrationByToken(ctx, sum[:])
	if err != nil {
		return HookResult{}, err
	}
	if header.Get(testHookHeader) == "1" {
		ctx = withTestHook(ctx)
	}
	if in.Status != "active" {
		_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: false, Summary: "Recebido com a conexão pausada — ignorado"})
		return HookResult{}, ErrHookPaused
	}
	if in.Kind == KindWhatsApp {
		return s.receiveWhatsApp(ctx, in, contentType, header, body)
	}
	if in.Kind != KindWebhookIn {
		return s.receiveConnector(ctx, in, contentType, header, body)
	}
	records, err := ParsePayload(contentType, body)
	if err != nil || len(records) == 0 {
		_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: false,
			Summary: "Não entendemos o que chegou (esperado JSON ou formulário)", Detail: map[string]any{"body": truncate(string(body), 2000)}})
		return HookResult{}, ErrBadPayload
	}
	if len(records) > 100 {
		records = records[:100]
	}
	opts := in.intakeOptions()
	custom := in.fieldMap()
	res := HookResult{Results: []IntakeResult{}}
	for i, flat := range records {
		// The site snippet tags forms with the visitor id: visits join the contact.
		visitor := flat["gc_visitor"]
		delete(flat, "gc_visitor")
		rec, _ := MapFields(flat, custom)
		r, err := s.Intake(ctx, in.CompanyID, opts, rec)
		if err == nil && visitor != "" && r.ContactID != "" && s.pg != nil {
			_ = s.pg.LinkVisitor(ctx, in.CompanyID, truncate(visitor, 64), r.ContactID)
		}
		entry := LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", Detail: map[string]any{"fields": flat}}
		if i == 0 {
			entry.Sample = flat
		}
		if err != nil {
			msg := errText(err)
			res.Errors = append(res.Errors, msg)
			entry.OK, entry.Summary = false, msg
		} else {
			res.Received++
			res.Results = append(res.Results, r)
			entry.OK, entry.Summary, entry.Received = true, intakeSummary(r), 1
		}
		if lerr := s.ints.LogIntegration(ctx, entry); lerr != nil {
			s.log.WarnContext(ctx, "integration log failed", "err", lerr)
		}
	}
	return res, nil
}

func (in Integration) intakeOptions() IntakeOptions {
	str := func(k string) string {
		v, _ := in.Config[k].(string)
		return v
	}
	create, ok := in.Config["createDeal"].(bool)
	if !ok {
		create = true
	}
	owner := str("ownerId")
	if owner == "" {
		owner = in.CreatedBy
	}
	return IntakeOptions{
		Provider: "int:" + in.ID, SourceName: in.Name, CreateDeal: create,
		StageID: str("stageId"), SourceID: str("sourceId"), OwnerID: owner,
	}
}

func (in Integration) fieldMap() map[string]string {
	out := map[string]string{}
	if m, ok := in.Config["fieldMap"].(map[string]any); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

func intakeSummary(r IntakeResult) string {
	who := r.ContactName
	if who == "" {
		who = "Cliente"
	}
	parts := []string{}
	switch {
	case r.ContactCreated:
		parts = append(parts, who+" entrou como contato novo")
	case r.ContactID != "":
		parts = append(parts, who+" já existia")
	}
	if r.OrgCreated {
		parts = append(parts, "empresa nova")
	}
	if r.DealCreated {
		parts = append(parts, "negociação criada")
	}
	if r.Filled > 0 {
		parts = append(parts, fmt.Sprintf("%d %s completados", r.Filled, plural(r.Filled, "campo", "campos")))
	}
	if len(parts) == 0 {
		return "Recebido"
	}
	return strings.Join(parts, " · ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func errText(err error) string {
	var fe *FieldError
	if errors.As(err, &fe) {
		return fe.Message
	}
	return "Erro ao salvar"
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

/* ── Importar planilha / outro CRM ──────────────────────────────────────── */

type ImportRequest struct {
	Name       string   `json:"name"` // e.g. the file name; shown as the source
	CreateDeal bool     `json:"createDeal"`
	StageID    string   `json:"stageId"`
	SourceID   string   `json:"sourceId"`
	Rows       []Record `json:"rows"`
}

type ImportSummary struct {
	Total           int           `json:"total"`
	ContactsCreated int           `json:"contactsCreated"`
	ContactsUpdated int           `json:"contactsUpdated"`
	OrgsCreated     int           `json:"organizationsCreated"`
	DealsCreated    int           `json:"dealsCreated"`
	Errors          []ImportError `json:"errors"`
}

type ImportError struct {
	Row     int    `json:"row"`
	Message string `json:"message"`
}

// Import brings spreadsheet rows in (already mapped to CRM fields on screen).
func (s *Service) Import(ctx context.Context, u auth.User, req ImportRequest) (ImportSummary, error) {
	if err := s.canManage(u); err != nil {
		return ImportSummary{}, err
	}
	if len(req.Rows) > 500 {
		return ImportSummary{}, &FieldError{"rows", "Envie no máximo 500 linhas por vez."}
	}
	for _, id := range []string{req.StageID, req.SourceID} {
		if id != "" && !IsID(id) {
			return ImportSummary{}, ErrInvalidRef
		}
	}
	in, err := s.ints.EnsureBuiltin(ctx, u.CompanyID, KindImport, "Planilhas e outros CRMs")
	if err != nil {
		return ImportSummary{}, err
	}
	name := collapse(req.Name)
	if name == "" {
		name = "Planilha"
	}
	opts := IntakeOptions{Provider: "planilha", SourceName: truncate(name, 60), CreateDeal: req.CreateDeal, StageID: req.StageID, SourceID: req.SourceID, OwnerID: u.ID}
	sum := ImportSummary{Total: len(req.Rows), Errors: []ImportError{}}
	for i, row := range req.Rows {
		r, err := s.Intake(ctx, u.CompanyID, opts, row)
		if err != nil {
			sum.Errors = append(sum.Errors, ImportError{Row: i + 1, Message: errText(err)})
			continue
		}
		switch {
		case r.ContactCreated:
			sum.ContactsCreated++
		case r.ContactID != "":
			sum.ContactsUpdated++
		}
		if r.OrgCreated {
			sum.OrgsCreated++
		}
		if r.DealCreated {
			sum.DealsCreated++
		}
	}
	ok := len(sum.Errors) < sum.Total || sum.Total == 0
	_ = s.ints.LogIntegration(ctx, LogEntry{
		CompanyID: u.CompanyID, IntegrationID: in.ID, Direction: "in", OK: ok, Received: sum.Total - len(sum.Errors),
		Summary: fmt.Sprintf("%s: %d %s — %d contatos novos, %d atualizados, %d negociações", opts.SourceName, sum.Total,
			plural(sum.Total, "linha", "linhas"), sum.ContactsCreated, sum.ContactsUpdated, sum.DealsCreated),
	})
	return sum, nil
}

/* ── Config cleaning ────────────────────────────────────────────────────── */

func cleanInConfig(c map[string]any) (map[string]any, error) {
	out := map[string]any{}
	create, ok := c["createDeal"].(bool)
	if !ok {
		create = true
	}
	out["createDeal"] = create
	for _, k := range []string{"stageId", "sourceId", "ownerId"} {
		if v, ok := c[k].(string); ok && v != "" {
			if !IsID(v) {
				return nil, ErrInvalidRef
			}
			out[k] = v
		}
	}
	if v, ok := c["preset"].(string); ok && len(v) <= 40 {
		out["preset"] = v
	}
	if m, ok := c["fieldMap"].(map[string]any); ok {
		fm := map[string]any{}
		for k, v := range m {
			t, _ := v.(string)
			if len(k) > 200 || (t != "" && !slices.Contains(Targets, Target(t))) {
				return nil, &FieldError{"fieldMap", "Mapeamento de campos inválido."}
			}
			if t != "" {
				fm[k] = t
			}
		}
		out["fieldMap"] = fm
	}
	return out, nil
}

func (s *Service) cleanOutConfig(ctx context.Context, c map[string]any) (map[string]any, error) {
	raw, _ := c["url"].(string)
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(raw) > 500 {
		return nil, &FieldError{"url", "Cole o endereço completo, começando com https://"}
	}
	if err := s.sender.checkHost(ctx, u.Hostname()); err != nil {
		return nil, &FieldError{"url", "Esse endereço não é permitido (rede interna)."}
	}
	events := []any{}
	if list, ok := c["events"].([]any); ok {
		for _, e := range list {
			t, _ := e.(string)
			if slices.ContainsFunc(OutEvents, func(o struct {
				Type, Label string
				Default     bool
			}) bool {
				return o.Type == t
			}) && !slices.Contains(events, any(t)) {
				events = append(events, t)
			}
		}
	} else {
		for _, e := range OutEvents {
			if e.Default {
				events = append(events, e.Type)
			}
		}
	}
	if len(events) == 0 {
		return nil, &FieldError{"events", "Escolha pelo menos um aviso."}
	}
	return map[string]any{"url": raw, "events": events}, nil
}

/* ── Secrets ────────────────────────────────────────────────────────────── */

func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// newToken returns a link token and its SHA-256 (only the hash is stored).
func newToken() (string, []byte) {
	t := randomString(24)
	sum := sha256.Sum256([]byte(t))
	return t, sum[:]
}

func hmacHex(b []byte) string { return hex.EncodeToString(b) }

// enrichCompanyLater is enrichLater without a user (integrations).
func (s *Service) enrichCompanyLater(companyID, orgID string) {
	s.enrichLater(auth.User{CompanyID: companyID}, orgID)
}
