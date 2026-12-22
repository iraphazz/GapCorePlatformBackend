package crm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAutomationMatchesAndRender(t *testing.T) {
	stage := "11111111-1111-1111-1111-111111111111"
	cases := []struct {
		tr          Trigger
		typ, actor  string
		data        map[string]any
		want        bool
		wantKey     string
		description string
	}{
		{Trigger{Type: "deal_created", By: "any"}, "deal.created", "user", nil, true, "created", "any creator"},
		{Trigger{Type: "deal_created", By: "integration"}, "deal.created", "user", nil, false, "", "a person is not an integration"},
		{Trigger{Type: "deal_created", By: "integration"}, "deal.created", "integration", nil, true, "created", "lead from an integration"},
		{Trigger{Type: "deal_created", By: "person"}, "deal.created", "user", nil, true, "created", "created by a person"},
		{Trigger{Type: "stage_entered", StageID: stage}, "deal.stage_changed", "user", map[string]any{"toId": stage}, true, "stage:" + stage, "moved in"},
		{Trigger{Type: "stage_entered", StageID: stage}, "deal.stage_changed", "user", map[string]any{"toId": "x"}, false, "", "another stage"},
		{Trigger{Type: "stage_entered", StageID: stage}, "deal.created", "user", map[string]any{"stageId": stage}, true, "stage:" + stage, "created in it"},
		{Trigger{Type: "deal_won"}, "deal.won", "user", nil, true, "won", "won"},
		{Trigger{Type: "deal_won"}, "deal.lost", "user", nil, false, "", "lost is not won"},
		{Trigger{Type: "deal_lost"}, "deal.lost", "user", nil, true, "lost", "lost"},
	}
	for _, c := range cases {
		key, ok := matches(c.tr, c.typ, c.actor, c.data)
		if ok != c.want || (ok && key != c.wantKey) {
			t.Errorf("%s: matches = %q,%v want %q,%v", c.description, key, ok, c.wantKey, c.want)
		}
	}
	d := Deal{Title: "Plano anual", Contact: &ContactRef{Name: "Renata Lima"}}
	if got := render("Olá, {{nome}}! Sobre {{ negociacao }} e {{negociação}}.", d); got != "Olá, Renata! Sobre Plano anual e Plano anual." {
		t.Fatalf("render = %q", got)
	}
}

// fakeWA is a "minha própria API" WhatsApp that records what it was asked to send.
type fakeWA struct {
	mu   sync.Mutex
	sent []map[string]any
	fail bool
}

func (f *fakeWA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"fora da janela de 24 horas"}`))
		return
	}
	var m map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &m)
	f.sent = append(f.sent, m)
	_, _ = w.Write([]byte(`{"id":"wamid.` + time.Now().Format("150405.000000000") + `"}`))
}

type autoEnv struct {
	*testCompany
	stages []Stage
}

func newAutoEnv(t *testing.T) *autoEnv {
	tc := newTestCompany(t)
	ps, err := tc.pg.Pipelines(context.Background(), tc.id)
	if err != nil || len(ps) == 0 || len(ps[0].Stages) < 3 {
		t.Fatalf("pipelines: %v %v", ps, err)
	}
	return &autoEnv{tc, ps[0].Stages}
}

func (e *autoEnv) rule(t *testing.T, name string, tr Trigger, ac Action) Automation {
	t.Helper()
	a, err := e.svc.CreateAutomation(context.Background(), e.admin, AutomationFields{Name: &name, Trigger: &tr, Action: &ac})
	if err != nil {
		t.Fatalf("rule %s: %v", name, err)
	}
	return a
}

func (e *autoEnv) deal(t *testing.T, a Actor, title, contact, owner string) Deal {
	t.Helper()
	d, err := e.pg.CreateDeal(context.Background(), e.id, a, NewDeal{Title: title, ContactID: contact, OwnerID: owner})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// eventually runs the engine until cond holds (the API's own engine may be
// running too; either one does the work, once).
func (e *autoEnv) eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 40; i++ {
		if err := e.svc.AutomationTick(context.Background()); err != nil {
			t.Fatal(err)
		}
		if cond() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// settle runs the engine a few times so nothing pending is left.
func (e *autoEnv) settle(t *testing.T) {
	t.Helper()
	e.eventually(t, "no pending runs", func() bool {
		var n int
		_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM crm_automation_runs WHERE company_id = $1 AND status = 'pending'`, e.id).Scan(&n)
		return n == 0
	})
}

func (e *autoEnv) bellCount(t *testing.T, user, title string) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM notifications WHERE user_id = $1 AND title = $2`, user, title).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAutomationTriggers(t *testing.T) {
	e := newAutoEnv(t)
	ctx := context.Background()
	me := e.admin.ID
	notify := func(text string) Action { return Action{Type: "notify", Text: text, To: me} }
	e.rule(t, "Entrou", Trigger{Type: "stage_entered", StageID: e.stages[2].ID}, notify("entrou na etapa"))
	e.rule(t, "Lead", Trigger{Type: "deal_created", By: "integration"}, notify("lead novo"))
	e.rule(t, "Pessoa", Trigger{Type: "deal_created", By: "person"}, notify("criada por pessoa"))
	won := e.rule(t, "Ganha", Trigger{Type: "deal_won"}, notify("venda ganha"))
	e.rule(t, "Perdida", Trigger{Type: "deal_lost"}, notify("venda perdida"))
	stale := e.rule(t, "Parada", Trigger{Type: "deal_stale", Days: 3, StageID: e.stages[0].ID}, notify("parada há 3 dias"))

	byPerson := e.deal(t, actorOf(e.admin), "Feita à mão", "", me)
	byLead := e.deal(t, Actor{Name: "Formulário do site", Integration: "int:teste"}, "Veio do site", "", me)
	e.settle(t)
	if e.bellCount(t, me, "criada por pessoa") != 1 || e.bellCount(t, me, "lead novo") != 1 {
		t.Fatalf("deal_created: pessoa=%d lead=%d", e.bellCount(t, me, "criada por pessoa"), e.bellCount(t, me, "lead novo"))
	}

	// Entering the stage fires once per deal, even if it comes back later.
	to := e.stages[2].ID
	if _, err := e.pg.UpdateDeal(ctx, e.id, actorOf(e.admin), byPerson.ID, DealChange{StageID: &to}); err != nil {
		t.Fatal(err)
	}
	back, again := e.stages[1].ID, e.stages[2].ID
	_, _ = e.pg.UpdateDeal(ctx, e.id, actorOf(e.admin), byPerson.ID, DealChange{StageID: &back})
	_, _ = e.pg.UpdateDeal(ctx, e.id, actorOf(e.admin), byPerson.ID, DealChange{StageID: &again})
	e.settle(t)
	if n := e.bellCount(t, me, "entrou na etapa"); n != 1 {
		t.Fatalf("stage_entered ran %d times, want 1", n)
	}

	if _, err := e.pg.SetDealStatus(ctx, e.id, actorOf(e.admin), byPerson.ID, StatusWon, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pg.SetDealStatus(ctx, e.id, actorOf(e.admin), byLead.ID, StatusLost, "", ""); err != nil {
		t.Fatal(err)
	}
	e.settle(t)
	if e.bellCount(t, me, "venda ganha") != 1 || e.bellCount(t, me, "venda perdida") != 1 {
		t.Fatal("won/lost should each fire once")
	}

	// Parada há N dias: only deals that went stale after the rule was turned on.
	old := e.deal(t, actorOf(e.admin), "Esquecida", "", me)
	older := e.deal(t, actorOf(e.admin), "Esquecida antes da regra", "", me)
	if _, err := e.pool.Exec(ctx, `UPDATE crm_deals SET stage_changed_at = now() - interval '4 days' WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE crm_deals SET stage_changed_at = now() - interval '30 days' WHERE id = $1`, older.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE crm_automations SET activated_at = now() - interval '2 days' WHERE id = $1`, stale.ID); err != nil {
		t.Fatal(err)
	}
	e.settle(t)
	e.settle(t)
	if n := e.bellCount(t, me, "parada há 3 dias"); n != 1 {
		t.Fatalf("deal_stale ran %d times, want 1 (the deal stale before the rule doesn't count)", n)
	}
	var key string
	if err := e.pool.QueryRow(ctx, `SELECT entity_id::text FROM crm_automation_runs WHERE automation_id = $1`, stale.ID).Scan(&key); err != nil || key != old.ID {
		t.Fatalf("stale run should be for %s, got %s %v", old.ID, key, err)
	}

	// Turned off: it stops.
	off := false
	if _, err := e.svc.UpdateAutomation(ctx, e.admin, won.ID, AutomationFields{Active: &off}); err != nil {
		t.Fatal(err)
	}
	third := e.deal(t, actorOf(e.admin), "Mais uma", "", me)
	if _, err := e.pg.SetDealStatus(ctx, e.id, actorOf(e.admin), third.ID, StatusWon, "", ""); err != nil {
		t.Fatal(err)
	}
	e.settle(t)
	if n := e.bellCount(t, me, "venda ganha"); n != 1 {
		t.Fatalf("a rule turned off must not run, ran %d", n)
	}

	// A rule never fires on its own events.
	on := true
	if _, err := e.svc.UpdateAutomation(ctx, e.admin, won.ID, AutomationFields{Active: &on}); err != nil {
		t.Fatal(err)
	}
	fourth := e.deal(t, actorOf(e.admin), "Eco", "", me)
	if err := emit(ctx, e.pool, e.id, Actor{Name: "Automação “Ganha”", Automation: won.ID}, "deal", fourth.ID, "deal.won", nil); err != nil {
		t.Fatal(err)
	}
	e.settle(t)
	if n := e.bellCount(t, me, "venda ganha"); n != 1 {
		t.Fatalf("a rule fired itself (%d)", n)
	}
}

func TestAutomationActions(t *testing.T) {
	e := newAutoEnv(t)
	ctx := context.Background()
	fake := &fakeWA{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	_, hash := newToken()
	if _, err := e.pg.CreateIntegration(ctx, e.id, e.admin.ID, Integration{Kind: KindWhatsApp, Name: "WhatsApp teste", Status: "active",
		Config: map[string]any{"provider": "custom", "sendUrl": srv.URL}}, hash); err != nil {
		t.Fatal(err)
	}
	lead := Actor{Name: "Formulário do site", Integration: "int:teste"}

	// Tarefa: "Lead novo → ligar em 1 hora", for the deal's owner.
	call := e.rule(t, "Lead novo → ligar", Trigger{Type: "deal_created", By: "integration"},
		Action{Type: "create_task", Kind: "call", Title: "Ligar para {{nome}}", DueInMinutes: 60, Owner: "deal_owner"})
	renata := e.contact(t, "Renata Lima", "11988887777", "")
	d := e.deal(t, lead, "Plano anual", renata, e.sellerA.ID)
	var task Task
	e.eventually(t, "task created", func() bool {
		ts, _ := e.pg.Tasks(ctx, e.id, TaskFilter{DealID: d.ID, When: "all", Limit: 10})
		if len(ts) == 1 {
			task = ts[0]
		}
		return len(ts) == 1
	})
	if task.Kind != "call" || task.Title != "Ligar para Renata" || task.Owner == nil || task.Owner.ID != e.sellerA.ID {
		t.Fatalf("task: %+v", task)
	}
	if due := time.Until(task.DueAt); due < 55*time.Minute || due > 65*time.Minute {
		t.Fatalf("due in %v, want ~1h", due)
	}
	// The deal's history names the rule.
	evs, _ := e.pg.Events(ctx, e.id, "deal", d.ID)
	found := false
	for _, ev := range evs {
		if ev.Type == "task.created" && ev.ActorKind == "system" && ev.ActorName == "Automação “Lead novo → ligar”" {
			found = true
		}
	}
	if !found {
		t.Fatalf("history should show the rule: %+v", evs)
	}
	off := false
	_, _ = e.svc.UpdateAutomation(ctx, e.admin, call.ID, AutomationFields{Active: &off})

	// Rodízio: Ana, Bruno, Ana.
	e.rule(t, "Distribuir leads", Trigger{Type: "deal_created", By: "integration"},
		Action{Type: "assign", Mode: "round_robin", UserIDs: []string{e.sellerA.ID, e.sellerB.ID}})
	var ids []string
	for _, title := range []string{"Lead 1", "Lead 2", "Lead 3"} {
		ids = append(ids, e.deal(t, lead, title, "", "").ID)
	}
	owners := func() []string {
		var out []string
		for _, id := range ids {
			x, _ := e.pg.Deal(ctx, e.id, id)
			o := ""
			if x.Owner != nil {
				o = x.Owner.ID
			}
			out = append(out, o)
		}
		return out
	}
	e.eventually(t, "deals handed out", func() bool { o := owners(); return o[0] != "" && o[1] != "" && o[2] != "" })
	if o := owners(); o[0] != e.sellerA.ID || o[1] != e.sellerB.ID || o[2] != e.sellerA.ID {
		t.Fatalf("round robin: %v", o)
	}

	// Handing out and "ligar para o responsável" on the same lead: the task
	// goes to the new owner.
	ligar := e.rule(t, "Ligar para o lead", Trigger{Type: "deal_created", By: "integration"},
		Action{Type: "create_task", Kind: "call", Title: "Ligar", DueInMinutes: 0, Owner: "deal_owner"})
	l4 := e.deal(t, lead, "Lead 4", "", "")
	var t4 Task
	e.eventually(t, "lead 4 task", func() bool {
		ts, _ := e.pg.Tasks(ctx, e.id, TaskFilter{DealID: l4.ID, When: "all", Limit: 10})
		if len(ts) == 1 {
			t4 = ts[0]
		}
		return len(ts) == 1
	})
	if t4.Owner == nil || t4.Owner.ID != e.sellerB.ID {
		t.Fatalf("the task should follow the round robin (Bruno): %+v", t4.Owner)
	}
	_, _ = e.svc.UpdateAutomation(ctx, e.admin, ligar.ID, AutomationFields{Active: &off})

	// Responsável fixo.
	e.rule(t, "Grandes contas", Trigger{Type: "stage_entered", StageID: e.stages[1].ID}, Action{Type: "assign", Mode: "fixed", UserID: e.sellerB.ID})
	st := e.stages[1].ID
	if _, err := e.pg.UpdateDeal(ctx, e.id, actorOf(e.admin), d.ID, DealChange{StageID: &st}); err != nil {
		t.Fatal(err)
	}
	e.eventually(t, "fixed owner", func() bool { x, _ := e.pg.Deal(ctx, e.id, d.ID); return x.Owner != nil && x.Owner.ID == e.sellerB.ID })

	// Aviso no sino para os gestores.
	e.rule(t, "Perdeu", Trigger{Type: "deal_lost"}, Action{Type: "notify", Text: "Perdemos {{negociacao}}", To: "managers"})
	if _, err := e.pg.SetDealStatus(ctx, e.id, actorOf(e.admin), ids[0], StatusLost, "", ""); err != nil {
		t.Fatal(err)
	}
	e.eventually(t, "managers notified", func() bool { return e.bellCount(t, e.admin.ID, "Perdemos Lead 1") == 1 })
	if e.bellCount(t, e.sellerA.ID, "Perdemos Lead 1") != 0 {
		t.Fatal("sellers are not managers")
	}

	// WhatsApp de agradecimento, with the variables filled.
	e.rule(t, "Agradecer", Trigger{Type: "deal_won"}, Action{Type: "send_whatsapp", Text: "Obrigado, {{nome}}! {{negociacao}} confirmado."})
	if _, err := e.pg.SetDealStatus(ctx, e.id, actorOf(e.admin), d.ID, StatusWon, "", ""); err != nil {
		t.Fatal(err)
	}
	e.eventually(t, "whatsapp sent", func() bool { fake.mu.Lock(); defer fake.mu.Unlock(); return len(fake.sent) == 1 })
	fake.mu.Lock()
	sent := fake.sent[0]
	fake.mu.Unlock()
	if sent["message"] != "Obrigado, Renata! Plano anual confirmado." || !strings.HasSuffix(sent["phone"].(string), "11988887777") {
		t.Fatalf("sent: %v", sent)
	}
	e.settle(t)
	evs, _ = e.pg.Events(ctx, e.id, "deal", d.ID)
	found = false
	for _, ev := range evs {
		found = found || (ev.Type == "automation.ran" && ev.ActorName == "Automação “Agradecer”")
	}
	if !found {
		t.Fatal("the WhatsApp sent should be in the deal's history")
	}

	// The provider refuses (e.g. Meta outside 24 h): the run fails once, is
	// recorded and rings the owner's bell; it is not retried forever.
	fake.mu.Lock()
	fake.fail = true
	fake.mu.Unlock()
	d2 := e.deal(t, actorOf(e.admin), "Plano mensal", renata, e.sellerA.ID)
	if _, err := e.pg.SetDealStatus(ctx, e.id, actorOf(e.admin), d2.ID, StatusWon, "", ""); err != nil {
		t.Fatal(err)
	}
	e.settle(t)
	var status, errText string
	if err := e.pool.QueryRow(ctx, `SELECT status, coalesce(error, '') FROM crm_automation_runs WHERE entity_id = $1`, d2.ID).Scan(&status, &errText); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(errText, "24 horas") {
		t.Fatalf("failed send: %s %q", status, errText)
	}
	if e.bellCount(t, e.sellerA.ID, "A automação “Agradecer” não funcionou em Plano mensal") != 1 {
		t.Fatal("the owner should hear about the failure")
	}
	list, err := e.svc.Automations(ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Name == "Agradecer" && (a.Runs != 1 || a.Failures != 1 || a.LastError == "") {
			t.Fatalf("stats: %+v", a)
		}
	}
}

func TestAutomationValidationAndPermissions(t *testing.T) {
	e := newAutoEnv(t)
	ctx := context.Background()
	name := "X"
	tr, ac := Trigger{Type: "deal_won"}, Action{Type: "notify", Text: "oi"}
	if _, err := e.svc.CreateAutomation(ctx, e.sellerA, AutomationFields{Name: &name, Trigger: &tr, Action: &ac}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sellers can't create automations: %v", err)
	}
	if _, err := e.svc.Automations(ctx, e.sellerA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sellers can't list automations: %v", err)
	}
	bad := []struct {
		tr Trigger
		ac Action
	}{
		{Trigger{Type: "whenever"}, ac},
		{Trigger{Type: "stage_entered"}, ac},
		{Trigger{Type: "stage_entered", StageID: "11111111-1111-1111-1111-111111111111"}, ac},
		{Trigger{Type: "deal_stale", Days: 0}, ac},
		{tr, Action{Type: "explode"}},
		{tr, Action{Type: "create_task", Kind: "dance", Title: "x"}},
		{tr, Action{Type: "create_task", Kind: "call", Title: "x", DueInMinutes: -5}},
		{tr, Action{Type: "send_whatsapp", Text: "  "}},
		{tr, Action{Type: "assign", Mode: "fixed", UserID: "11111111-1111-1111-1111-111111111111"}},
		{tr, Action{Type: "notify", Text: strings.Repeat("a", 201)}},
	}
	for i, b := range bad {
		if _, err := e.svc.CreateAutomation(ctx, e.admin, AutomationFields{Name: &name, Trigger: &b.tr, Action: &b.ac}); err == nil {
			t.Errorf("case %d should be rejected: %+v %+v", i, b.tr, b.ac)
		}
	}
	a, err := e.svc.CreateAutomation(ctx, e.admin, AutomationFields{Name: &name, Trigger: &tr, Action: &ac})
	if err != nil || a.Action.To != "deal_owner" || !a.Active {
		t.Fatalf("defaults: %+v %v", a, err)
	}
	if err := e.svc.DeleteAutomation(ctx, e.admin, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteAutomation(ctx, e.admin, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
}
