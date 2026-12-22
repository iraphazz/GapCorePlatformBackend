package crm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

func TestValidCPF(t *testing.T) {
	for cpf, want := range map[string]bool{"52998224725": true, "52998224724": false, "11111111111": false, "1234567890": false} {
		if ValidCPF(cpf) != want {
			t.Errorf("ValidCPF(%s) != %v", cpf, want)
		}
	}
}

func TestProposalLifecycle(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	tc.svc.WithIntegrations(tc.pg, IntegrationConfig{AppURL: "http://localhost:5173"})

	price, name := int64(150000), "Plano anual"
	prod, err := tc.pg.CreateProduct(ctx, tc.id, actorOf(tc.admin), ProductFields{Name: &name, PriceCents: &price})
	if err != nil {
		t.Fatal(err)
	}
	renata := tc.contact(t, "Renata Lima", "11988887777", tc.sellerA.ID)
	deal, err := tc.pg.CreateDeal(ctx, tc.id, actorOf(tc.sellerA), NewDeal{Title: "Plano para a equipe", ContactID: renata, OwnerID: tc.sellerA.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tc.svc.SetDealItems(ctx, tc.sellerA, deal.ID, []DealItem{{ProductID: prod.ID, Name: name, Quantity: 2, UnitPriceCents: price, DiscountCents: 10000}}); err != nil {
		t.Fatal(err)
	}

	// Generated: a copy of the items, number 1, valid for 7 days.
	p, err := tc.svc.CreateProposal(ctx, tc.sellerA, deal.ID, NewProposal{PaymentTerms: "50% na assinatura, 50% em 30 dias"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Number != 1 || p.Status != "draft" || p.TotalCents != 290000 || len(p.Items) != 1 || p.Items[0].Quantity != 2 || p.ClientName != "Renata Lima" {
		t.Fatalf("created: %+v", p)
	}
	if want := time.Now().In(brt).AddDate(0, 0, 7).Format(time.DateOnly); p.ValidUntil != want {
		t.Fatalf("valid until %s, want %s", p.ValidUntil, want)
	}
	p2, _ := tc.svc.CreateProposal(ctx, tc.sellerA, deal.ID, NewProposal{ValidDays: 3})
	if p2.Number != 2 {
		t.Fatalf("numbers run per company: %d", p2.Number)
	}
	if err := tc.svc.DeleteProposal(ctx, tc.sellerA, p2.ID); err != nil {
		t.Fatal(err)
	}
	// Changing the deal later doesn't touch the document.
	if _, _, err := tc.svc.SetDealItems(ctx, tc.sellerA, deal.ID, nil); err != nil {
		t.Fatal(err)
	}
	if again, _ := tc.svc.Proposal(ctx, tc.sellerA, p.ID); again.TotalCents != 290000 || len(again.Items) != 1 {
		t.Fatal("the proposal is a copy, not a reference")
	}

	// Another seller can't reach it.
	if _, err := tc.svc.Proposal(ctx, tc.sellerB, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other seller: %v", err)
	}

	// Drafts can still change their text.
	terms := "À vista com 5% de desconto"
	if up, err := tc.svc.UpdateProposal(ctx, tc.sellerA, p.ID, ProposalChange{PaymentTerms: &terms}); err != nil || up.PaymentTerms != terms {
		t.Fatalf("draft edit: %+v %v", up, err)
	}

	// A link: the draft becomes "sent"; only the hash is stored.
	sent, err := tc.svc.SendProposal(ctx, tc.sellerA, p.ID, "link")
	if err != nil || sent.Proposal.Status != "sent" || !strings.HasPrefix(sent.Link, "http://localhost:5173/#/proposta/") {
		t.Fatalf("send: %+v %v", sent, err)
	}
	token := strings.TrimPrefix(sent.Link, "http://localhost:5173/#/proposta/")
	var stored []byte
	_ = tc.pool.QueryRow(ctx, `SELECT token_hash FROM crm_proposals WHERE id = $1`, p.ID).Scan(&stored)
	if strings.Contains(string(stored), token) || len(stored) != 32 {
		t.Fatal("only the SHA-256 of the token is stored")
	}

	// Sent: the text is fixed, the validity can move.
	var fe0 *FieldError
	if _, err := tc.svc.UpdateProposal(ctx, tc.sellerA, p.ID, ProposalChange{Notes: &terms}); !errors.As(err, &fe0) {
		t.Fatalf("sent proposals keep their text: %v", err)
	}
	later := time.Now().In(brt).AddDate(0, 0, 10).Format(time.DateOnly)
	if up, err := tc.svc.UpdateProposal(ctx, tc.sellerA, p.ID, ProposalChange{ValidUntil: &later}); err != nil || up.ValidUntil != later {
		t.Fatalf("validity: %+v %v", up, err)
	}

	// The team looking doesn't count; the client does, once.
	if pub, err := tc.svc.PublicProposal(ctx, token, &tc.sellerA); err != nil || pub.Status != "sent" {
		t.Fatalf("team look: %+v %v", pub.Status, err)
	}
	pub, err := tc.svc.PublicProposal(ctx, token, nil)
	if err != nil || pub.Status != "viewed" || pub.Company.Name == "" || pub.DealID != "" || pub.Items[0].Name != "Plano anual" {
		t.Fatalf("client look: %+v %v", pub, err)
	}
	_, _ = tc.svc.PublicProposal(ctx, token, nil)
	evs, _ := tc.pg.Events(ctx, tc.id, "deal", deal.ID)
	views := 0
	for _, e := range evs {
		if e.Type == "proposal.viewed" {
			views++
		}
	}
	if views != 1 {
		t.Fatalf("viewed recorded %d times", views)
	}
	if _, err := tc.svc.PublicProposal(ctx, "token-que-nao-existe-123456", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invalid token: %v", err)
	}

	// Accepting needs a name, a valid e-mail or CPF and the terms.
	var fe *FieldError
	for _, bad := range []ProposalAnswer{
		{Accept: true, Name: "", Document: "renata@lima.com", Terms: true},
		{Accept: true, Name: "Renata Lima", Document: "529.982.247-24", Terms: true},
		{Accept: true, Name: "Renata Lima", Document: "não sei", Terms: true},
		{Accept: true, Name: "Renata Lima", Document: "529.982.247-25", Terms: false},
	} {
		if _, err := tc.svc.AnswerProposal(ctx, token, bad, "203.0.113.9", "Teste"); !errors.As(err, &fe) {
			t.Errorf("should refuse %+v: %v", bad, err)
		}
	}
	acc, err := tc.svc.AnswerProposal(ctx, token, ProposalAnswer{Accept: true, Name: "Renata Lima", Document: "529.982.247-25", Terms: true}, "203.0.113.9", "Mozilla/5.0 Teste")
	if err != nil || acc.Status != "accepted" || acc.AcceptedDoc != "52998224725" {
		t.Fatalf("accept: %+v %v", acc, err)
	}
	var ip, agent string
	_ = tc.pool.QueryRow(ctx, `SELECT host(accepted_ip), accepted_agent FROM crm_proposals WHERE id = $1`, p.ID).Scan(&ip, &agent)
	if ip != "203.0.113.9" || agent != "Mozilla/5.0 Teste" {
		t.Fatalf("recorded: %s %s", ip, agent)
	}
	if _, err := tc.svc.AnswerProposal(ctx, token, ProposalAnswer{Accept: false, Reason: "mudei de ideia"}, "", ""); !errors.As(err, &fe) {
		t.Fatal("an answered proposal can't be answered again")
	}

	// A new link replaces the old one.
	again, err := tc.svc.SendProposal(ctx, tc.sellerA, p.ID, "link")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tc.svc.PublicProposal(ctx, token, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal("the old link should stop working")
	}
	if again.Proposal.Status != "accepted" {
		t.Fatal("a new link keeps the answer")
	}

	// Expired: can't be accepted, and says so.
	p3, _ := tc.svc.CreateProposal(ctx, tc.sellerA, deal.ID, NewProposal{ValidDays: 1})
	s3, _ := tc.svc.SendProposal(ctx, tc.sellerA, p3.ID, "link")
	if _, err := tc.pool.Exec(ctx, `UPDATE crm_proposals SET valid_until = current_date - 2 WHERE id = $1`, p3.ID); err != nil {
		t.Fatal(err)
	}
	t3 := strings.TrimPrefix(s3.Link, "http://localhost:5173/#/proposta/")
	if pub, _ := tc.svc.PublicProposal(ctx, t3, nil); pub.Status != "expired" {
		t.Fatalf("expired: %s", pub.Status)
	}
	if _, err := tc.svc.AnswerProposal(ctx, t3, ProposalAnswer{Accept: true, Name: "Renata", Document: "renata@lima.com", Terms: true}, "", ""); !errors.As(err, &fe) || !strings.Contains(fe.Message, "venceu") {
		t.Fatalf("expired accept: %v", err)
	}
	if _, err := tc.svc.SendProposal(ctx, tc.sellerA, p3.ID, "link"); !errors.As(err, &fe) {
		t.Fatal("an expired proposal must get a new validity before being sent")
	}

	// Declining records the reason.
	p4, _ := tc.svc.CreateProposal(ctx, tc.sellerA, deal.ID, NewProposal{})
	s4, _ := tc.svc.SendProposal(ctx, tc.sellerA, p4.ID, "link")
	t4 := strings.TrimPrefix(s4.Link, "http://localhost:5173/#/proposta/")
	if d, err := tc.svc.AnswerProposal(ctx, t4, ProposalAnswer{Accept: false, Reason: "Achei caro"}, "", ""); err != nil || d.Status != "declined" || d.DeclineReason != "Achei caro" {
		t.Fatalf("decline: %+v %v", d, err)
	}

	// WhatsApp needs a connection; e-mail needs SMTP: clear messages, link untouched.
	if _, err := tc.svc.SendProposal(ctx, tc.sellerA, p3.ID, "email"); !errors.As(err, &fe) {
		t.Fatalf("no SMTP: %v", err)
	}
}

func TestCompanyProfile(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	p := CompanyProfile{TradeName: " Lima  Eventos ", CNPJ: "11.222.333/0001-81", Phone: "(11) 3333-4444", Email: "contato@lima.com.br",
		Logo: "data:image/png;base64,iVBORw0KGgo="}
	if _, err := tc.svc.UpdateCompanyProfile(ctx, tc.sellerA, p); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sellers can't change it: %v", err)
	}
	got, err := tc.svc.UpdateCompanyProfile(ctx, tc.admin, p)
	if err != nil || got.TradeName != "Lima Eventos" || got.CNPJ != "11222333000181" || got.Phone != "1133334444" || !strings.HasPrefix(got.Logo, "data:image/png") {
		t.Fatalf("profile: %+v %v", got, err)
	}
	for _, bad := range []CompanyProfile{
		{CNPJ: "11.222.333/0001-82"},
		{Logo: "data:image/svg+xml;base64,PHN2Zz4="},
		{Logo: "javascript:alert(1)"},
		{Logo: "data:image/png;base64," + strings.Repeat("A", maxLogo)},
		{Email: "não é e-mail"},
	} {
		if _, err := tc.svc.UpdateCompanyProfile(ctx, tc.admin, bad); !errors.Is(err, ErrInvalidField) {
			t.Errorf("should refuse %+v: %v", bad.CNPJ+bad.Email, err)
		}
	}
	if got, _ := tc.svc.CompanyProfile(ctx, auth.User{CompanyID: tc.id}); got.TradeName != "Lima Eventos" {
		t.Fatal("read back")
	}
}
