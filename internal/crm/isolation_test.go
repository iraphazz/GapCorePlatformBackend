package crm

// Company isolation: everything a company has must be invisible and untouchable
// for another company — even for its admin, even knowing the ids. Two kinds of
// leak are checked:
//   - direct: B reads, changes or deletes one of A's records by id;
//   - by reference: B creates or changes its own records pointing at A's ids
//     (A's contact in B's deal, A's product in B's items, A's seller as owner…).

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestCompanyIsolation(t *testing.T) {
	a, b := newTestCompany(t), newTestCompany(t)
	ctx := context.Background()
	a.svc.WithIntegrations(a.pg, IntegrationConfig{AppURL: "http://localhost:5173"})
	b.svc.WithIntegrations(b.pg, IntegrationConfig{AppURL: "http://localhost:5173"})

	// ── A's data ──
	secret := "Cliente Secreto da Empresa A"
	contact := a.contact(t, secret, "11977776666", a.sellerA.ID)
	orgName := "Organização Secreta A"
	org, err := a.svc.CreateOrganization(ctx, a.admin, OrganizationFields{Name: &orgName})
	if err != nil {
		t.Fatal(err)
	}
	price, prodName := int64(99000), "Produto Secreto A"
	prod, err := a.svc.CreateProduct(ctx, a.admin, ProductFields{Name: &prodName, PriceCents: &price})
	if err != nil {
		t.Fatal(err)
	}
	deal, err := a.svc.CreateDeal(ctx, a.sellerA, NewDeal{Title: "Negociação Secreta A", ValueCents: 500000, ContactID: contact, OrganizationID: org.ID, OwnerID: a.sellerA.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.svc.SetDealItems(ctx, a.sellerA, deal.ID, []DealItem{{ProductID: prod.ID, Name: prodName, Quantity: 1, UnitPriceCents: price}}); err != nil {
		t.Fatal(err)
	}
	kind, title, due := "call", "Tarefa Secreta A", time.Now().Add(time.Hour).Format(time.RFC3339)
	task, err := a.svc.CreateTask(ctx, a.sellerA, TaskFields{Kind: &kind, Title: &title, DueAt: &due, DealID: &deal.ID})
	if err != nil {
		t.Fatal(err)
	}
	note, err := a.svc.AddNote(ctx, a.sellerA, "deal", deal.ID, "Nota secreta A")
	if err != nil {
		t.Fatal(err)
	}
	prop, err := a.svc.CreateProposal(ctx, a.sellerA, deal.ID, NewProposal{})
	if err != nil {
		t.Fatal(err)
	}
	autoName := "Automação Secreta A"
	tr, ac := Trigger{Type: "deal_won"}, Action{Type: "notify", Text: "oi"}
	auto, err := a.svc.CreateAutomation(ctx, a.admin, AutomationFields{Name: &autoName, Trigger: &tr, Action: &ac})
	if err != nil {
		t.Fatal(err)
	}
	integ, err := a.svc.CreateIntegration(ctx, a.admin, NewIntegration{Kind: KindWebhookIn, Name: "Link Secreto A"})
	if err != nil {
		t.Fatal(err)
	}
	pipes, err := a.pg.Pipelines(ctx, a.id)
	if err != nil || len(pipes) == 0 || len(pipes[0].Stages) == 0 {
		t.Fatalf("A's pipelines: %v %v", pipes, err)
	}
	pipe, stage := pipes[0], pipes[0].Stages[0]
	fieldA, err := a.svc.CreateCustomField(ctx, a.admin, CustomField{Entity: "deal", Label: "Campo Secreto A", Type: "text"})
	if err != nil {
		t.Fatal(err)
	}
	month := time.Now().In(brt).Format("2006-01")
	if _, err := a.svc.SetGoal(ctx, a.admin, GoalChange{Month: month, UserID: a.sellerA.ID, Metric: "revenue", Target: 1000000}); err != nil {
		t.Fatal(err)
	}

	// Each of these must fail when B's admin asks for A's records.
	bx := b.admin
	denied := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("LEAK: %s worked across companies", what)
		}
	}

	// ── Direct reads ──
	_, err = b.svc.Contact(ctx, bx, contact)
	denied("read contact", err)
	_, err = b.svc.Organization(ctx, bx, org.ID)
	denied("read organization", err)
	_, err = b.svc.Deal(ctx, bx, deal.ID)
	denied("read deal", err)
	if items, err := b.svc.DealItems(ctx, bx, deal.ID); err == nil && len(items) > 0 {
		t.Error("LEAK: read deal items across companies")
	}
	if ps, err := b.svc.DealProposals(ctx, bx, deal.ID); err == nil && len(ps) > 0 {
		t.Error("LEAK: read deal proposals across companies")
	}
	_, err = b.svc.Proposal(ctx, bx, prop.ID)
	denied("read proposal", err)
	if tl, err := b.svc.Timeline(ctx, bx, "deal", deal.ID); err == nil && (len(tl.Events) > 0 || len(tl.Notes) > 0) {
		t.Error("LEAK: read deal history across companies")
	}
	if c, err := b.svc.Conversation(ctx, bx, contact); err == nil && (c.Phone != "" || len(c.Messages) > 0) {
		t.Error("LEAK: read conversation across companies")
	}
	_, err = b.svc.AutomationRuns(ctx, bx, auto.ID)
	denied("read automation runs", err)
	_, err = b.svc.IntegrationLogs(ctx, bx, integ.Integration.ID)
	denied("read integration logs", err)

	// ── Lists and reports ──
	if ds, _ := b.svc.Deals(ctx, bx, DealFilter{}); len(ds) > 0 {
		t.Errorf("LEAK: B lists %d deals of A", len(ds))
	}
	if cs, _ := b.svc.Contacts(ctx, bx, ListFilter{Query: "Secreto"}); len(cs) > 0 {
		t.Error("LEAK: B finds A's contacts")
	}
	if os, _ := b.svc.Organizations(ctx, bx, ListFilter{Query: "Secreta"}); len(os) > 0 {
		t.Error("LEAK: B finds A's organizations")
	}
	if ps, _ := b.svc.Products(ctx, bx, "Secreto", false); len(ps) > 0 {
		t.Error("LEAK: B finds A's products")
	}
	if ts, _ := b.svc.Tasks(ctx, bx, TaskFilter{When: "all"}); len(ts) > 0 {
		t.Errorf("LEAK: B lists %d tasks of A", len(ts))
	}
	if as, _ := b.svc.Automations(ctx, bx); len(as) > 0 {
		t.Error("LEAK: B lists A's automations")
	}
	if fs, _ := b.svc.CustomFields(ctx, bx); len(fs) > 0 {
		t.Error("LEAK: B lists A's custom fields")
	}
	if items, _, _ := b.svc.Inbox(ctx, bx, InboxFilter{View: "all", Me: bx.ID}); len(items) > 0 {
		t.Error("LEAK: B's inbox shows A's conversations")
	}
	if hub, err := b.svc.Hub(ctx, bx); err == nil {
		for _, i := range hub.Integrations {
			if i.ID == integ.Integration.ID {
				t.Error("LEAK: B's hub shows A's integration")
			}
		}
	}
	if rep, err := b.svc.Report(ctx, bx, ReportFilter{From: time.Now().AddDate(0, -1, 0), To: time.Now().Add(time.Hour)}); err == nil && rep.Created.Count > 0 {
		t.Error("LEAK: B's report counts A's deals")
	}
	for _, entity := range []string{"deals", "contacts", "organizations", "tasks"} {
		var buf bytes.Buffer
		if err := b.svc.Export(ctx, bx, entity, &buf); err == nil && strings.Contains(buf.String(), "Secret") {
			t.Errorf("LEAK: B's %s export has A's data", entity)
		}
	}
	if g, err := b.svc.Goals(ctx, bx, month); err == nil {
		for _, r := range g.Rows {
			if r.User != nil && r.User.ID == a.sellerA.ID {
				t.Error("LEAK: B's goals show A's seller")
			}
		}
	}

	// ── Direct changes ──
	newName := "invadido"
	_, err = b.svc.UpdateContact(ctx, bx, contact, ContactFields{Name: &newName})
	denied("update contact", err)
	_, err = b.svc.UpdateOrganization(ctx, bx, org.ID, OrganizationFields{Name: &newName})
	denied("update organization", err)
	_, err = b.svc.UpdateDeal(ctx, bx, deal.ID, DealChange{Title: &newName})
	denied("update deal", err)
	_, err = b.svc.Win(ctx, bx, deal.ID)
	denied("win deal", err)
	_, _, err = b.svc.SetDealItems(ctx, bx, deal.ID, nil)
	denied("replace deal items", err)
	_, err = b.svc.UpdateTask(ctx, bx, task.ID, TaskFields{Title: &newName})
	denied("update task", err)
	_, err = b.svc.UpdateProduct(ctx, bx, prod.ID, ProductFields{Name: &newName})
	denied("update product", err)
	_, err = b.svc.UpdateProposal(ctx, bx, prop.ID, ProposalChange{Notes: &newName})
	denied("update proposal", err)
	_, err = b.svc.SendProposal(ctx, bx, prop.ID, "link")
	denied("send proposal", err)
	_, err = b.svc.CreateProposal(ctx, bx, deal.ID, NewProposal{})
	denied("create proposal on A's deal", err)
	_, err = b.svc.UpdateAutomation(ctx, bx, auto.ID, AutomationFields{Name: &newName})
	denied("update automation", err)
	_, err = b.svc.UpdateIntegration(ctx, bx, integ.Integration.ID, IntegrationChange{Name: &newName})
	denied("update integration", err)
	_, err = b.svc.RotateLink(ctx, bx, integ.Integration.ID)
	denied("rotate integration link", err)
	_, err = b.svc.UpdateConversation(ctx, bx, contact, ConversationChange{AssignedTo: &bx.ID})
	denied("assign conversation", err)
	_, err = b.svc.AddNote(ctx, bx, "deal", deal.ID, "nota de B")
	denied("note on A's deal", err)
	denied("edit A's note", b.svc.EditNote(ctx, bx, note.ID, "editada", false))
	_, err = b.svc.RenamePipeline(ctx, bx, pipe.ID, newName)
	denied("rename pipeline", err)
	denied("rename stage", b.svc.RenameStage(ctx, bx, stage.ID, newName))
	_, err = b.svc.CreateStage(ctx, bx, pipe.ID, newName)
	denied("add stage to A's pipeline", err)
	_, err = b.svc.UpdateCustomField(ctx, bx, fieldA.ID, CustomFieldChange{Label: &newName})
	denied("update custom field", err)

	// ── By reference ──
	_, err = b.svc.CreateDeal(ctx, bx, NewDeal{Title: "B com contato de A", ContactID: contact})
	denied("B's deal with A's contact", err)
	_, err = b.svc.CreateDeal(ctx, bx, NewDeal{Title: "B com organização de A", OrganizationID: org.ID})
	denied("B's deal with A's organization", err)
	_, err = b.svc.CreateDeal(ctx, bx, NewDeal{Title: "B com dono de A", OwnerID: a.sellerA.ID})
	denied("B's deal owned by A's seller", err)
	_, err = b.svc.CreateDeal(ctx, bx, NewDeal{Title: "B no funil de A", PipelineID: pipe.ID, StageID: stage.ID})
	denied("B's deal in A's pipeline", err)
	_, err = b.svc.CreateContact(ctx, bx, ContactFields{Name: &newName, OrganizationID: &org.ID})
	denied("B's contact in A's organization", err)
	_, err = b.svc.CreateContact(ctx, bx, ContactFields{Name: &newName, OwnerID: &a.sellerA.ID})
	denied("B's contact owned by A's seller", err)
	bTitle := "Tarefa de B"
	_, err = b.svc.CreateTask(ctx, bx, TaskFields{Kind: &kind, Title: &bTitle, DueAt: &due, DealID: &deal.ID})
	denied("B's task on A's deal", err)
	_, err = b.svc.CreateTask(ctx, bx, TaskFields{Kind: &kind, Title: &bTitle, DueAt: &due, ContactID: &contact})
	denied("B's task on A's contact", err)
	_, err = b.svc.CreateTask(ctx, bx, TaskFields{Kind: &kind, Title: &bTitle, DueAt: &due, OwnerID: &a.sellerA.ID})
	denied("B's task owned by A's seller", err)
	bDeal, err := b.svc.CreateDeal(ctx, bx, NewDeal{Title: "Negociação de B"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.svc.SetDealItems(ctx, bx, bDeal.ID, []DealItem{{ProductID: prod.ID, Name: "x", Quantity: 1, UnitPriceCents: 1}}); err == nil {
		t.Error("LEAK: B's deal took A's product")
	}
	_, err = b.svc.UpdateDeal(ctx, bx, bDeal.ID, DealChange{ContactID: &contact})
	denied("move B's deal to A's contact", err)
	_, err = b.svc.UpdateDeal(ctx, bx, bDeal.ID, DealChange{StageID: &stage.ID})
	denied("move B's deal to A's stage", err)
	_, err = b.svc.UpdateDeal(ctx, bx, bDeal.ID, DealChange{OwnerID: &a.sellerA.ID})
	denied("give B's deal to A's seller", err)
	trB := Trigger{Type: "stage_entered", StageID: stage.ID}
	_, err = b.svc.CreateAutomation(ctx, bx, AutomationFields{Name: &newName, Trigger: &trB, Action: &ac})
	denied("B's automation on A's stage", err)
	acB := Action{Type: "assign", Mode: "fixed", UserID: a.sellerA.ID}
	_, err = b.svc.CreateAutomation(ctx, bx, AutomationFields{Name: &newName, Trigger: &tr, Action: &acB})
	denied("B's automation assigning to A's seller", err)
	_, err = b.svc.SetGoal(ctx, bx, GoalChange{Month: month, UserID: a.sellerA.ID, Metric: "revenue", Target: 1})
	denied("B's goal for A's seller", err)
	_, err = b.svc.UpdateConversation(ctx, bx, contact, ConversationChange{AssignedTo: &a.sellerB.ID})
	denied("assign A's conversation to A's other seller from B", err)

	// ── Deletions ──
	denied("trash contact", b.svc.SetContactDeleted(ctx, bx, contact, true))
	denied("trash organization", b.svc.SetOrganizationDeleted(ctx, bx, org.ID, true))
	denied("trash deal", b.svc.SetDealDeleted(ctx, bx, deal.ID, true))
	denied("trash task", b.svc.SetTaskDeleted(ctx, bx, task.ID, true))
	denied("delete product", b.svc.DeleteProduct(ctx, bx, prod.ID))
	denied("delete proposal", b.svc.DeleteProposal(ctx, bx, prop.ID))
	denied("delete automation", b.svc.DeleteAutomation(ctx, bx, auto.ID))
	denied("delete integration", b.svc.DeleteIntegration(ctx, bx, integ.Integration.ID))
	denied("delete custom field", b.svc.DeleteCustomField(ctx, bx, fieldA.ID))
	denied("delete stage", b.svc.DeleteStage(ctx, bx, stage.ID, ""))
	denied("delete pipeline", b.svc.DeletePipeline(ctx, bx, pipe.ID))

	// ── A is untouched ──
	d, err := a.svc.Deal(ctx, a.admin, deal.ID)
	if err != nil || d.Title != "Negociação Secreta A" || d.Status != StatusOpen || d.Contact == nil || d.Contact.ID != contact {
		t.Errorf("A's deal changed: %+v %v", d, err)
	}
	if c, err := a.svc.Contact(ctx, a.admin, contact); err != nil || c.Name != secret {
		t.Errorf("A's contact changed: %+v %v", c, err)
	}
	if items, err := a.svc.DealItems(ctx, a.admin, deal.ID); err != nil || len(items) != 1 {
		t.Errorf("A's items changed: %+v %v", items, err)
	}
	if p, err := a.svc.Proposal(ctx, a.admin, prop.ID); err != nil || p.Status != "draft" || p.Notes != "" {
		t.Errorf("A's proposal changed: %+v %v", p, err)
	}
	if as, err := a.svc.Automations(ctx, a.admin); err != nil || len(as) != 1 || as[0].Name != autoName {
		t.Errorf("A's automations changed: %+v %v", as, err)
	}
	if ps, _ := a.pg.Pipelines(ctx, a.id); len(ps) != len(pipes) || ps[0].Name != pipe.Name || len(ps[0].Stages) != len(pipe.Stages) || ps[0].Stages[0].Name != stage.Name {
		t.Error("A's pipeline changed")
	}
}
