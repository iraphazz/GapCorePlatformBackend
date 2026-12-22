package crm

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestInboxConversationLifecycle(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	contact := tc.contact(t, "Renata Lima", "11988887777", tc.sellerA.ID)
	in := func(body string, at time.Time) {
		t.Helper()
		if _, _, err := tc.pg.InsertMessage(ctx, MessageRow{CompanyID: tc.id, ContactID: contact, Direction: "in",
			Phone: "11988887777", Body: body, Status: "received", At: at}, Actor{Name: "WhatsApp"}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(u testUser) InboxItem {
		t.Helper()
		it, err := tc.pg.InboxItem(ctx, tc.id, contact, u.seller, u.id)
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	admin := testUser{tc.admin.ID, false}

	first := time.Now().Add(-10 * time.Minute).Truncate(time.Millisecond)
	in("Oi, quero um orçamento", first)
	in("Para 20 pessoas", first.Add(time.Minute))
	it := get(admin)
	if it.Unread != 2 || it.WaitingSince == nil || !it.WaitingSince.Equal(first) || it.Status != "open" {
		t.Fatalf("after two messages: %+v", it)
	}
	if it.AssignedTo == nil || it.AssignedTo.ID != tc.sellerA.ID {
		t.Fatalf("the contact's owner should have it: %+v", it.AssignedTo)
	}
	if it.Preview != "Para 20 pessoas" || it.LastDirection != "in" {
		t.Fatalf("preview: %q %q", it.Preview, it.LastDirection)
	}

	// A manager peeking doesn't read it for the seller; the seller does.
	if err := tc.pg.MarkConversationRead(ctx, tc.id, contact, tc.admin.ID); err != nil {
		t.Fatal(err)
	}
	if get(admin).Unread != 2 {
		t.Fatal("a manager's peek must not clear the seller's unread count")
	}
	if err := tc.pg.MarkConversationRead(ctx, tc.id, contact, tc.sellerA.ID); err != nil {
		t.Fatal(err)
	}
	if get(admin).Unread != 0 {
		t.Fatal("the responsável reading should clear it")
	}

	// Answering ends the wait; a reply that fails brings it back.
	id, _, err := tc.pg.InsertMessage(ctx, MessageRow{CompanyID: tc.id, ContactID: contact, Direction: "out", Phone: "11988887777",
		Body: "Claro!", Status: "sending", AuthorID: tc.sellerA.ID, At: time.Now()}, actorOf(tc.sellerA))
	if err != nil {
		t.Fatal(err)
	}
	if it := get(admin); it.WaitingSince != nil || it.LastDirection != "out" {
		t.Fatalf("answered: %+v", it)
	}
	if err := tc.pg.FinishMessage(ctx, id, "failed", "", "fora do ar"); err != nil {
		t.Fatal(err)
	}
	if it := get(admin); it.WaitingSince == nil || !it.WaitingSince.Equal(first) {
		t.Fatalf("a failed reply should leave the client waiting: %+v", it.WaitingSince)
	}
	if _, _, err := tc.pg.InsertMessage(ctx, MessageRow{CompanyID: tc.id, ContactID: contact, Direction: "out", Phone: "11988887777",
		Body: "Claro!", Status: "sent", AuthorID: tc.sellerA.ID, At: time.Now()}, actorOf(tc.sellerA)); err != nil {
		t.Fatal(err)
	}

	// Resolved goes back to open when the client writes again.
	resolved := "resolved"
	if _, err := tc.svc.UpdateConversation(ctx, tc.sellerA, contact, ConversationChange{Status: &resolved}); err != nil {
		t.Fatal(err)
	}
	if get(admin).Status != "resolved" {
		t.Fatal("should be resolved")
	}
	in("Mais uma dúvida", time.Now())
	if it := get(admin); it.Status != "open" || it.Unread != 1 || it.WaitingSince == nil {
		t.Fatalf("the client wrote again: %+v", it)
	}

	// The history tells what happened.
	evs, err := tc.pg.Events(ctx, tc.id, "contact", contact)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range evs {
		found = found || e.Type == "conversation.resolved"
	}
	if !found {
		t.Fatal("conversation.resolved should be in the contact's history")
	}
}

type testUser struct {
	id     string
	seller bool
}

func TestInboxSellerSeesOnlyTheirsAndUnassigned(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	mine := tc.contact(t, "Cliente da Ana", "11911110001", tc.sellerA.ID)
	other := tc.contact(t, "Cliente do Bruno", "11911110002", tc.sellerB.ID)
	nobody := tc.contact(t, "Lead novo", "11911110003", "")
	for _, c := range []string{mine, other, nobody} {
		if _, _, err := tc.pg.InsertMessage(ctx, MessageRow{CompanyID: tc.id, ContactID: c, Direction: "in", Phone: "11911110000",
			Body: "Olá", Status: "received", At: time.Now()}, Actor{Name: "WhatsApp"}); err != nil {
			t.Fatal(err)
		}
	}

	list, counts, err := tc.svc.Inbox(ctx, tc.sellerA, InboxFilter{View: "all"})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, it := range list {
		seen[it.Contact.ID] = true
	}
	if !seen[mine] || !seen[nobody] || seen[other] || len(list) != 2 {
		t.Fatalf("seller should see theirs and the unassigned one only: %v", seen)
	}
	if counts.Mine != 1 || counts.Unassigned != 1 || counts.All != 2 || counts.Waiting != 2 || counts.Unread != 2 {
		t.Fatalf("counts: %+v", counts)
	}
	if list, _, _ := tc.svc.Inbox(ctx, tc.admin, InboxFilter{View: "all"}); len(list) != 3 {
		t.Fatalf("admin sees all three, got %d", len(list))
	}
	if list, _, _ := tc.svc.Inbox(ctx, tc.sellerA, InboxFilter{View: "unassigned"}); len(list) != 1 || list[0].Contact.ID != nobody {
		t.Fatalf("unassigned view: %+v", list)
	}
	if list, _, _ := tc.svc.Inbox(ctx, tc.sellerA, InboxFilter{View: "all", Query: "911110001"}); len(list) != 1 || list[0].Contact.ID != mine {
		t.Fatalf("search by phone: %+v", list)
	}

	// Another seller's conversation can't be opened, read, changed or answered.
	if _, err := tc.svc.UpdateConversation(ctx, tc.sellerA, other, ConversationChange{AssignedTo: &tc.sellerA.ID}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("taking another seller's conversation: %v", err)
	}
	if err := tc.svc.ReadConversation(ctx, tc.sellerA, other); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reading another seller's conversation: %v", err)
	}
	conv, err := tc.svc.Conversation(ctx, tc.sellerA, other)
	if err != nil || len(conv.Messages) != 0 || conv.With != "Bruno" {
		t.Fatalf("contact panel should hide it: %+v %v", conv, err)
	}
	var fe *FieldError
	if _, err := tc.svc.SendMessage(ctx, tc.sellerA, other, "oi"); !errors.As(err, &fe) || fe.Message != "Esta conversa está com Bruno." {
		t.Fatalf("answering another seller's conversation should fail: %v", err)
	}

	// The lead's negotiation is the admin's: the seller is told, not offered a second one.
	title := "Lead novo"
	if _, err := tc.pg.CreateDeal(ctx, tc.id, actorOf(tc.admin), NewDeal{Title: title, ContactID: nobody, OwnerID: tc.admin.ID}); err != nil {
		t.Fatal(err)
	}
	if it, err := tc.pg.InboxItem(ctx, tc.id, nobody, true, tc.sellerA.ID); err != nil || it.Deal != nil || it.DealWith != "Admin" {
		t.Fatalf("seller and the admin's deal: %+v %v", it, err)
	}
	if it, _ := tc.pg.InboxItem(ctx, tc.id, nobody, false, tc.admin.ID); it.Deal == nil || it.DealWith != "" {
		t.Fatalf("admin opens it: %+v", it)
	}

	// Taking the unassigned one makes it hers.
	it, err := tc.svc.UpdateConversation(ctx, tc.sellerA, nobody, ConversationChange{AssignedTo: &tc.sellerA.ID})
	if err != nil || it.AssignedTo == nil || it.AssignedTo.ID != tc.sellerA.ID {
		t.Fatalf("take: %+v %v", it, err)
	}
	// Passing it on: she no longer sees it.
	it, err = tc.svc.UpdateConversation(ctx, tc.sellerA, nobody, ConversationChange{AssignedTo: &tc.sellerB.ID})
	if err != nil || it.Status != "gone" {
		t.Fatalf("pass on: %+v %v", it, err)
	}
}

func TestCompanySettingsReplyAlert(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	cs, err := tc.svc.CompanySettings(ctx, tc.sellerA)
	if err != nil || cs.ReplyAlertMinutes != 30 {
		t.Fatalf("default: %+v %v", cs, err)
	}
	m := 45
	if _, err := tc.svc.UpdateCompanySettings(ctx, tc.sellerA, CompanySettingsChange{ReplyAlertMinutes: &m}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sellers can't change it: %v", err)
	}
	if cs, err = tc.svc.UpdateCompanySettings(ctx, tc.admin, CompanySettingsChange{ReplyAlertMinutes: &m}); err != nil || cs.ReplyAlertMinutes != 45 {
		t.Fatalf("admin: %+v %v", cs, err)
	}
	for _, bad := range []int{-1, 3, 2000} {
		if _, err := tc.svc.UpdateCompanySettings(ctx, tc.admin, CompanySettingsChange{ReplyAlertMinutes: &bad}); !errors.Is(err, ErrInvalidField) {
			t.Errorf("%d should be rejected: %v", bad, err)
		}
	}
	off := 0
	if cs, _ = tc.svc.UpdateCompanySettings(ctx, tc.admin, CompanySettingsChange{ReplyAlertMinutes: &off}); cs.ReplyAlertMinutes != 0 {
		t.Fatal("0 turns it off")
	}
}

func TestConversationFollowsDealOwner(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	lead := tc.contact(t, "Lead do site", "11977776666", "")
	d, err := tc.pg.CreateDeal(ctx, tc.id, actorOf(tc.admin), NewDeal{Title: "Lead", ContactID: lead})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tc.pg.InsertMessage(ctx, MessageRow{CompanyID: tc.id, ContactID: lead, Direction: "in", Phone: "11977776666",
		Body: "Oi", Status: "received", At: time.Now()}, Actor{Name: "WhatsApp"}); err != nil {
		t.Fatal(err)
	}
	owner := func() string {
		id, _, _ := tc.pg.ConversationOwner(ctx, tc.id, lead)
		return id
	}
	if owner() != "" {
		t.Fatal("no owner yet")
	}
	// Handed out (e.g. by the round robin): the conversation goes along.
	if _, err := tc.pg.UpdateDeal(ctx, tc.id, Actor{Name: "Automação"}, d.ID, DealChange{OwnerID: &tc.sellerA.ID}); err != nil {
		t.Fatal(err)
	}
	if owner() != tc.sellerA.ID {
		t.Fatal("the conversation should follow the deal to Ana")
	}
	// Someone took the conversation on purpose: a later deal change leaves it.
	if err := tc.pg.AssignConversation(ctx, tc.id, actorOf(tc.admin), lead, tc.admin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tc.pg.UpdateDeal(ctx, tc.id, actorOf(tc.admin), d.ID, DealChange{OwnerID: &tc.sellerB.ID}); err != nil {
		t.Fatal(err)
	}
	if owner() != tc.admin.ID {
		t.Fatal("a conversation someone else has stays with them")
	}
}
