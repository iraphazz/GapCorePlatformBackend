package crm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

func TestClaudeRequest(t *testing.T) {
	p := claudeParams(AIRequest{System: aiExtractPrompt, User: "Conversa…", Schema: aiExtractSchema, Effort: "medium", MaxTokens: 8000})
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "claude-opus-5-5" || body["max_tokens"] != float64(8000) {
		t.Fatalf("model/max_tokens: %v %v", body["model"], body["max_tokens"])
	}
	sys := body["system"].([]any)[0].(map[string]any)
	if sys["text"] != aiExtractPrompt || sys["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatalf("the stable system prompt should be cached: %v", sys)
	}
	if strings.Contains(sys["text"].(string), "Conversa…") {
		t.Fatal("the conversation must not be in the cached system prompt")
	}
	msg := body["messages"].([]any)[0].(map[string]any)
	if msg["role"] != "user" || msg["content"].([]any)[0].(map[string]any)["text"] != "Conversa…" {
		t.Fatalf("user message: %v", msg)
	}
	if body["thinking"].(map[string]any)["type"] != "adaptive" {
		t.Fatalf("thinking: %v", body["thinking"])
	}
	oc := body["output_config"].(map[string]any)
	format := oc["format"].(map[string]any)
	if oc["effort"] != "medium" || format["type"] != "json_schema" || format["schema"].(map[string]any)["additionalProperties"] != false {
		t.Fatalf("output_config: %v", oc)
	}
	if body["fallbacks"] != "default" {
		t.Fatalf("fallbacks: %v", body["fallbacks"])
	}
	if len(p.Betas) != 1 || p.Betas[0] != anthropic.AnthropicBetaServerSideFallback2026_07_01 {
		t.Fatalf("betas: %v", p.Betas)
	}
	// Every object in the schema lists all its properties as required (structured outputs).
	var check func(m map[string]any)
	check = func(m map[string]any) {
		if m["type"] == "object" {
			props := m["properties"].(map[string]any)
			if len(m["required"].([]string)) != len(props) {
				t.Errorf("object with optional properties: %v", m)
			}
			for _, v := range props {
				check(v.(map[string]any))
			}
		}
		if items, ok := m["items"].(map[string]any); ok {
			check(items)
		}
	}
	for _, s := range []map[string]any{aiSummarySchema, aiRepliesSchema, aiExtractSchema} {
		check(s)
	}
}

func TestClaudeResponse(t *testing.T) {
	var ok anthropic.BetaMessage
	if err := json.Unmarshal([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
		"content":[{"type":"thinking","thinking":"","signature":"x"},{"type":"text","text":"{\"summary\":\"Quer orçamento\",\"wants\":\"preço\",\"mood\":\"interessado\"}"}],
		"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":900,"cache_creation_input_tokens":0}}`), &ok); err != nil {
		t.Fatal(err)
	}
	res, err := claudeResult(&ok)
	if err != nil || res.InputTokens != 1000 || res.OutputTokens != 40 {
		t.Fatalf("result: %+v %v", res, err)
	}
	var sum AISummary
	if err := json.Unmarshal([]byte(res.JSON), &sum); err != nil || sum.Summary != "Quer orçamento" || sum.Mood != "interessado" {
		t.Fatalf("structured answer: %+v %v", sum, err)
	}

	var refused anthropic.BetaMessage
	_ = json.Unmarshal([]byte(`{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],
		"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"x"},"usage":{"input_tokens":50,"output_tokens":0}}`), &refused)
	if res, err := claudeResult(&refused); !errors.Is(err, ErrAIRefused) || res.InputTokens != 50 {
		t.Fatalf("refusal: %+v %v", res, err)
	}
}

func TestRedactAndTranscript(t *testing.T) {
	for in, want := range map[string]string{
		"minha senha é abc123, ok?":                      "minha [removido] ok?",
		"Password: hunter22":                             "[removido]",
		"use o token sk-ant-api03-AbCdEf1234567890xyz":   "use o [removido]",
		"a chave é sk-ant-api03-AbCdEf1234567890xyz":     "a chave é [removido]",
		"minha senha do portal é abc123xyz, se precisar": "minha [removido] se precisar",
		"cartão 4111 1111 1111 1111 vence 12/29":         "cartão [removido] vence 12/29",
		"me liga no 5511988887777":                       "me liga no 5511988887777",
		"o código do produto é X-200":                    "o código do produto é X-200",
		"código de verificação 482910":                   "[removido]",
		"chave: abcDEF123456ghiJKL789012mno":             "chave: [removido]",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
	at := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	var msgs []Message
	for i := 0; i < 70; i++ {
		dir := "in"
		if i%2 == 1 {
			dir = "out"
		}
		msgs = append(msgs, Message{Direction: dir, Body: strings.Repeat("x", 10) + string(rune('A'+i%26)), Author: "Ana", SentAt: at.Add(time.Duration(i) * time.Minute)})
	}
	tr := transcript(msgs, "Renata")
	lines := strings.Split(tr, "\n")
	if len(lines) != aiMaxMessages {
		t.Fatalf("keeps the last %d messages, got %d", aiMaxMessages, len(lines))
	}
	if !strings.HasPrefix(lines[0], "[10/11 12:20] Cliente (Renata):") || !strings.Contains(lines[1], "Empresa (Ana):") {
		t.Fatalf("lines (Brasília time, who said it): %q %q", lines[0], lines[1])
	}
	// The character budget keeps the newest messages.
	long := []Message{{Direction: "in", Body: "primeira", SentAt: at}, {Direction: "in", Body: strings.Repeat("y", 7990), SentAt: at.Add(time.Minute)}, {Direction: "in", Body: "última", SentAt: at.Add(2 * time.Minute)}}
	tr = transcript(long, "R")
	if strings.Contains(tr, "primeira") || !strings.Contains(tr, "última") || len([]rune(tr)) > aiMaxChars {
		t.Fatalf("budget: %d chars, first kept=%v", len([]rune(tr)), strings.Contains(tr, "primeira"))
	}
}

func TestSuggestionsFrom(t *testing.T) {
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, brt)
	stages := []Stage{{ID: "s1", Name: "Contato feito"}, {ID: "s2", Name: "Proposta enviada"}}
	catalog := []Product{{ID: "p1", Name: "Plano anual", PriceCents: 120000}}
	c := aiContext{contact: Contact{Name: "Renata", Email: "renata@ex.com"}, deal: &Deal{StageID: "s1", ValueCents: 0}}
	var x aiExtract
	_ = json.Unmarshal([]byte(`{"stageId":"s2","stageReason":"pediu proposta","valueReais":2400,"valueReason":"2 planos",
		"products":[{"productId":"p1","quantity":2,"reason":"quer 2"},{"productId":"inventado","quantity":1,"reason":""}],
		"task":{"title":"Mandar proposta","kind":"email","dueAt":"2026-11-11T10:00:00-03:00","reason":"combinou amanhã"},
		"email":"RENATA@ex.com","company":"Lima & Filhos","contactReason":"disse na conversa"}`), &x)
	got := map[string]AISuggestion{}
	for _, s := range suggestionsFrom(x, c, stages, catalog, now) {
		got[s.ID] = s
	}
	if got["stage"].StageID != "s2" || got["value"].ValueCents != 240000 {
		t.Fatalf("stage/value: %+v", got)
	}
	if p := got["products"].Products; len(p) != 1 || p[0].ProductID != "p1" || p[0].Quantity != 2 || p[0].UnitPriceCents != 120000 {
		t.Fatalf("only catalog products: %+v", p)
	}
	if tk := got["task"]; tk.TaskKind != "email" || tk.TaskDueAt == nil || tk.TaskDueAt.In(brt).Hour() != 10 {
		t.Fatalf("task: %+v", tk)
	}
	if _, ok := got["email"]; ok {
		t.Fatal("same e-mail (other case) is not a suggestion")
	}
	if got["company"].Company != "Lima & Filhos" {
		t.Fatal("company")
	}

	// Nothing invented: unknown stage, the current stage, a past date.
	_ = json.Unmarshal([]byte(`{"stageId":"s1","valueReais":0,"products":[],"task":{"title":"Ligar","kind":"call","dueAt":"2020-01-01T10:00:00-03:00"},"email":"não é email","company":""}`), &x)
	got = map[string]AISuggestion{}
	for _, s := range suggestionsFrom(x, c, stages, catalog, now) {
		got[s.ID] = s
	}
	if _, ok := got["stage"]; ok || got["value"].ID != "" || got["email"].ID != "" {
		t.Fatalf("should drop invalid ones: %+v", got)
	}
	if d := got["task"].TaskDueAt; d == nil || !d.After(now) || d.In(brt).Hour() != 9 {
		t.Fatalf("a past date becomes tomorrow 9h: %v", d)
	}
}

// fakeAI answers with canned JSON per feature and records the requests.
type fakeAI struct {
	mu      sync.Mutex
	reqs    []AIRequest
	answers map[string]string
	refuse  bool
}

func (f *fakeAI) Complete(_ context.Context, r AIRequest) (AIResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r)
	if f.refuse {
		return AIResult{InputTokens: 10}, ErrAIRefused
	}
	for prompt, ans := range f.answers {
		if r.System == prompt {
			return AIResult{JSON: ans, InputTokens: 500, OutputTokens: 80}, nil
		}
	}
	return AIResult{}, ErrAIUnavailable
}

func TestAssistantFlow(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	ps, _ := tc.pg.Pipelines(ctx, tc.id)
	stages := ps[0].Stages
	price := int64(120000)
	name := "Plano anual"
	prod, err := tc.pg.CreateProduct(ctx, tc.id, actorOf(tc.admin), ProductFields{Name: &name, PriceCents: &price})
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAI{answers: map[string]string{
		aiSummaryPrompt: `{"summary":"Pediu preço do plano anual.\nQuer para 2 pessoas.","wants":"Fechar o plano anual","mood":"interessado"}`,
		aiRepliesPrompt: `{"replies":["Claro, Renata! O plano anual sai por R$ 1.200 por pessoa.","Posso te mandar a proposta?","","Quarta não deveria aparecer","Nem a quinta"]}`,
		aiExtractPrompt: `{"stageId":"` + stages[2].ID + `","stageReason":"pediu proposta","valueReais":2400,"valueReason":"2 planos",
			"products":[{"productId":"` + prod.ID + `","quantity":2,"reason":"2 pessoas"}],
			"task":{"title":"Enviar proposta","kind":"email","dueAt":"` + time.Now().Add(48*time.Hour).Format(time.RFC3339) + `","reason":"combinou"},
			"email":"renata@lima.com.br","company":"Lima Eventos","contactReason":"informou"}`,
	}}
	tc.svc.WithAI(fake)

	renata := tc.contact(t, "Renata Lima", "11988887777", tc.sellerA.ID)
	deal, err := tc.pg.CreateDeal(ctx, tc.id, actorOf(tc.sellerA), NewDeal{Title: "Plano anual", ContactID: renata, OwnerID: tc.sellerA.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"Oi! Quanto custa o plano anual? Somos 2.", "Minha senha do portal é abc123xyz, se precisar"} {
		if _, _, err := tc.pg.InsertMessage(ctx, MessageRow{CompanyID: tc.id, ContactID: renata, Direction: "in", Phone: "11988887777",
			Body: body, Status: "received", At: time.Now()}, Actor{Name: "WhatsApp"}); err != nil {
			t.Fatal(err)
		}
	}

	// Off by default; only an admin turns it on.
	if _, err := tc.svc.AISummarize(ctx, tc.sellerA, renata); !errors.Is(err, ErrInvalidField) {
		t.Fatalf("off by default: %v", err)
	}
	on := true
	if _, err := tc.svc.UpdateAISettings(ctx, tc.sellerA, AISettingsChange{Enabled: &on}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sellers can't turn it on: %v", err)
	}
	a, err := tc.svc.UpdateAISettings(ctx, tc.admin, AISettingsChange{Enabled: &on})
	if err != nil || !a.Enabled || a.AcceptedBy != "Admin" || a.AcceptedAt == nil || !a.Available {
		t.Fatalf("turn on: %+v %v", a, err)
	}
	if b, _ := tc.svc.Bootstrap(ctx, tc.sellerA); !b.AI {
		t.Fatal("bootstrap should say the AI is on")
	}

	sum, err := tc.svc.AISummarize(ctx, tc.sellerA, renata)
	if err != nil || sum.Wants != "Fechar o plano anual" {
		t.Fatalf("summary: %+v %v", sum, err)
	}
	last := fake.reqs[len(fake.reqs)-1]
	if last.Effort != "low" || strings.Contains(last.User, "abc123xyz") || !strings.Contains(last.User, "[removido]") || !strings.Contains(last.User, "Quanto custa") {
		t.Fatalf("summary request: effort=%s user=%q", last.Effort, last.User)
	}

	replies, err := tc.svc.AIReplies(ctx, tc.sellerA, renata)
	if err != nil || len(replies) != 3 || replies[2] != "Quarta não deveria aparecer" {
		t.Fatalf("1 to 3 drafts, blanks dropped: %q %v", replies, err)
	}
	var sent int
	_ = tc.pool.QueryRow(ctx, `SELECT count(*) FROM crm_messages WHERE contact_id = $1 AND direction = 'out'`, renata).Scan(&sent)
	if sent != 0 {
		t.Fatal("drafts are never sent")
	}

	up, err := tc.svc.AIUpdateCRM(ctx, tc.sellerA, renata, "")
	if err != nil || up.Deal == nil || up.Deal.ID != deal.ID || len(up.Suggestions) != 6 {
		t.Fatalf("update: %+v %v", up, err)
	}
	if fake.reqs[len(fake.reqs)-1].Effort != "medium" || !strings.Contains(fake.reqs[len(fake.reqs)-1].User, prod.ID) {
		t.Fatal("extraction runs at medium effort and sees the catalog")
	}
	for _, sg := range up.Suggestions {
		if err := tc.svc.AIApply(ctx, tc.sellerA, renata, deal.ID, sg); err != nil {
			t.Fatalf("apply %s: %v", sg.ID, err)
		}
	}
	d, _ := tc.pg.Deal(ctx, tc.id, deal.ID)
	if d.StageID != stages[2].ID || d.ValueCents != 240000 || d.Products != 1 {
		t.Fatalf("deal after applying: stage=%s value=%d products=%d", d.StageID, d.ValueCents, d.Products)
	}
	items, _ := tc.pg.DealItems(ctx, tc.id, deal.ID)
	if len(items) != 1 || items[0].Quantity != 2 || items[0].UnitPriceCents != 120000 {
		t.Fatalf("items: %+v", items)
	}
	c, _ := tc.pg.Contact(ctx, tc.id, renata)
	if c.Email != "renata@lima.com.br" || c.Organization == nil || c.Organization.Name != "Lima Eventos" {
		t.Fatalf("contact: %+v", c)
	}
	ts, _ := tc.pg.Tasks(ctx, tc.id, TaskFilter{DealID: deal.ID, When: "all", Limit: 5})
	if len(ts) != 1 || ts[0].Title != "Enviar proposta" || ts[0].Owner == nil || ts[0].Owner.ID != tc.sellerA.ID {
		t.Fatalf("task: %+v", ts)
	}
	evs, _ := tc.pg.Events(ctx, tc.id, "deal", deal.ID)
	byAssistant := 0
	for _, e := range evs {
		if e.ActorKind == "system" && e.ActorName == AssistantName {
			byAssistant++
		}
	}
	if byAssistant < 3 {
		t.Fatalf("the deal's history should show the assistant: %d events", byAssistant)
	}

	// A tampered card: a product outside the catalog is refused.
	bad := AISuggestion{ID: "products", Products: []DealItem{{ProductID: "11111111-1111-1111-1111-111111111111", Quantity: 1}}}
	if err := tc.svc.AIApply(ctx, tc.sellerA, renata, deal.ID, bad); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("tampered product: %v", err)
	}
	// Another seller can't use the AI on Ana's conversation, nor apply to her deal.
	if _, err := tc.svc.AISummarize(ctx, tc.sellerB, renata); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other seller: %v", err)
	}
	if err := tc.svc.AIApply(ctx, tc.sellerB, renata, deal.ID, up.Suggestions[0]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other seller apply: %v", err)
	}

	// Usage is recorded and the monthly limit holds.
	a, _ = tc.svc.AISettings(ctx, tc.admin)
	if a.UsedThisMonth != 3 {
		t.Fatalf("used: %d", a.UsedThisMonth)
	}
	limit := 3
	if _, err := tc.svc.UpdateAISettings(ctx, tc.admin, AISettingsChange{MonthlyLimit: &limit}); err != nil {
		t.Fatal(err)
	}
	var fe *FieldError
	if _, err := tc.svc.AISummarize(ctx, tc.sellerA, renata); !errors.As(err, &fe) || !strings.Contains(fe.Message, "3 usos") {
		t.Fatalf("limit: %v", err)
	}
	limit = 100
	_, _ = tc.svc.UpdateAISettings(ctx, tc.admin, AISettingsChange{MonthlyLimit: &limit})

	// A refusal is a friendly error, and still counts.
	fake.refuse = true
	if _, err := tc.svc.AISummarize(ctx, tc.sellerA, renata); !errors.As(err, &fe) || fe != errAIRefused {
		t.Fatalf("refusal: %v", err)
	}
	var tokens int
	_ = tc.pool.QueryRow(ctx, `SELECT coalesce(sum(input_tokens), 0) FROM crm_ai_usage WHERE company_id = $1`, tc.id).Scan(&tokens)
	if tokens != 500*3+10 {
		t.Fatalf("tokens recorded: %d", tokens)
	}

	// Turned off: the buttons stop working.
	off := false
	_, _ = tc.svc.UpdateAISettings(ctx, tc.admin, AISettingsChange{Enabled: &off})
	fake.refuse = false
	if _, err := tc.svc.AIReplies(ctx, tc.sellerA, renata); !errors.As(err, &fe) || fe != errAIOff {
		t.Fatalf("off: %v", err)
	}
}
