package crm

// Propostas e orçamentos. "Gerar proposta" copies the negotiation's items and
// values into a numbered document (a copy: later changes to the deal don't
// touch it). The client opens it by a public link (#/proposta/<token>, only
// the token's SHA-256 is stored), and accepts — name, e-mail or CPF, the terms,
// with IP, browser and time recorded — or declines with a reason.
//
// Also the company's identity (logo, razão social, CNPJ…) shown on top.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

/* ── Identidade da empresa ──────────────────────────────────────────────── */

type CompanyProfile struct {
	// Name: the company's name in GapCore (fallback for TradeName).
	Name      string `json:"name"`
	TradeName string `json:"tradeName"`
	LegalName string `json:"legalName"`
	CNPJ      string `json:"cnpj"`
	Address   string `json:"address"`
	Phone     string `json:"phone"`
	Email     string `json:"email"`
	Website   string `json:"website"`
	// Logo: a data URL (PNG, JPEG or WebP).
	Logo string `json:"logo"`
}

func (s *PgStore) CompanyProfile(ctx context.Context, companyID string) (CompanyProfile, error) {
	var p CompanyProfile
	err := s.db.QueryRow(ctx, `SELECT c.name, coalesce(p.trade_name, ''), coalesce(p.legal_name, ''), coalesce(p.cnpj, ''),
			coalesce(p.address, ''), coalesce(p.phone, ''), coalesce(p.email::text, ''), coalesce(p.website, ''), coalesce(p.logo, '')
		FROM companies c LEFT JOIN company_profiles p ON p.company_id = c.id WHERE c.id = $1`, companyID).
		Scan(&p.Name, &p.TradeName, &p.LegalName, &p.CNPJ, &p.Address, &p.Phone, &p.Email, &p.Website, &p.Logo)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (s *PgStore) SetCompanyProfile(ctx context.Context, companyID string, p CompanyProfile) error {
	_, err := s.db.Exec(ctx, `INSERT INTO company_profiles (company_id, trade_name, legal_name, cnpj, address, phone, email, website, logo)
		VALUES ($1, nullif($2, ''), nullif($3, ''), nullif($4, ''), nullif($5, ''), nullif($6, ''), nullif($7, ''), nullif($8, ''), nullif($9, ''))
		ON CONFLICT (company_id) DO UPDATE SET trade_name = EXCLUDED.trade_name, legal_name = EXCLUDED.legal_name, cnpj = EXCLUDED.cnpj,
			address = EXCLUDED.address, phone = EXCLUDED.phone, email = EXCLUDED.email, website = EXCLUDED.website, logo = EXCLUDED.logo,
			updated_at = now()`,
		companyID, p.TradeName, p.LegalName, p.CNPJ, p.Address, p.Phone, p.Email, p.Website, p.Logo)
	return err
}

var logoRe = regexp.MustCompile(`^data:image/(png|jpeg|webp);base64,[A-Za-z0-9+/]+=*$`)

// maxLogo: about 290 KB of image once decoded.
const maxLogo = 400000

func (s *Service) CompanyProfile(ctx context.Context, u auth.User) (CompanyProfile, error) {
	pg, err := s.pgStore()
	if err != nil {
		return CompanyProfile{}, err
	}
	return pg.CompanyProfile(ctx, u.CompanyID)
}

func (s *Service) UpdateCompanyProfile(ctx context.Context, u auth.User, p CompanyProfile) (CompanyProfile, error) {
	if err := canConfigure(u); err != nil {
		return CompanyProfile{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return CompanyProfile{}, err
	}
	fields := []struct {
		v     *string
		max   int
		field string
	}{{&p.TradeName, 120, "tradeName"}, {&p.LegalName, 160, "legalName"}, {&p.Address, 300, "address"}, {&p.Website, 200, "website"}}
	for _, f := range fields {
		*f.v = collapse(*f.v)
		if utf8.RuneCountInString(*f.v) > f.max {
			return CompanyProfile{}, &FieldError{f.field, fmt.Sprintf("Use até %d caracteres.", f.max)}
		}
	}
	if p.CNPJ = Digits(p.CNPJ); p.CNPJ != "" && !ValidCNPJ(p.CNPJ) {
		return CompanyProfile{}, &FieldError{"cnpj", "CNPJ inválido. Confira os números."}
	}
	ph := &p.Phone
	if err := phone(&ph); err != nil {
		return CompanyProfile{}, err
	}
	p.Phone = str(ph)
	em := &p.Email
	if err := email(&em); err != nil {
		return CompanyProfile{}, err
	}
	p.Email = str(em)
	if p.Logo != "" && (len(p.Logo) > maxLogo || !logoRe.MatchString(p.Logo)) {
		return CompanyProfile{}, &FieldError{"logo", "Use uma imagem PNG, JPG ou WebP de até 290 KB."}
	}
	if err := pg.SetCompanyProfile(ctx, u.CompanyID, p); err != nil {
		return CompanyProfile{}, err
	}
	return pg.CompanyProfile(ctx, u.CompanyID)
}

/* ── Propostas ──────────────────────────────────────────────────────────── */

type ProposalItem struct {
	Name           string  `json:"name"`
	Description    string  `json:"description,omitempty"`
	Quantity       float64 `json:"quantity"`
	UnitPriceCents int64   `json:"unitPriceCents"`
	DiscountCents  int64   `json:"discountCents"`
	TotalCents     int64   `json:"totalCents"`
}

type Proposal struct {
	ID          string `json:"id"`
	DealID      string `json:"dealId,omitempty"`
	Number      int    `json:"number"`
	Title       string `json:"title"`
	ClientName  string `json:"clientName"`
	ClientEmail string `json:"clientEmail,omitempty"`
	ClientPhone string `json:"clientPhone,omitempty"`
	// Status: draft | sent | viewed | accepted | declined | expired
	Status        string         `json:"status"`
	ValidUntil    string         `json:"validUntil"` // YYYY-MM-DD
	PaymentTerms  string         `json:"paymentTerms,omitempty"`
	Notes         string         `json:"notes,omitempty"`
	TotalCents    int64          `json:"totalCents"`
	Items         []ProposalItem `json:"items"`
	SentAt        *time.Time     `json:"sentAt"`
	ViewedAt      *time.Time     `json:"viewedAt"`
	AcceptedAt    *time.Time     `json:"acceptedAt"`
	AcceptedName  string         `json:"acceptedName,omitempty"`
	AcceptedDoc   string         `json:"acceptedDoc,omitempty"`
	DeclinedAt    *time.Time     `json:"declinedAt"`
	DeclineReason string         `json:"declineReason,omitempty"`
	CreatedAt     time.Time      `json:"createdAt"`
	// HasLink: a link was generated (the client can open it).
	HasLink bool `json:"hasLink"`

	companyID string
	stored    string // the status column (before "expired")
}

// PublicProposal is what the client sees: the document and who sends it.
type PublicProposal struct {
	Proposal
	Company CompanyProfile `json:"company"`
}

const proposalCols = `p.id::text, p.company_id::text, coalesce(p.deal_id::text, ''), p.number, p.title, p.client_name,
	coalesce(p.client_email::text, ''), coalesce(p.client_phone, ''), p.status, p.valid_until::text, coalesce(p.payment_terms, ''),
	coalesce(p.notes, ''), p.total_cents, p.sent_at, p.viewed_at, p.accepted_at, coalesce(p.accepted_name, ''), coalesce(p.accepted_doc, ''),
	p.declined_at, coalesce(p.decline_reason, ''), p.created_at, p.token_hash IS NOT NULL`

// today is the current date in Brasília.
func today() string { return time.Now().In(brt).Format(time.DateOnly) }

func scanProposal(r pgx.Row) (Proposal, error) {
	var p Proposal
	err := r.Scan(&p.ID, &p.companyID, &p.DealID, &p.Number, &p.Title, &p.ClientName, &p.ClientEmail, &p.ClientPhone, &p.stored,
		&p.ValidUntil, &p.PaymentTerms, &p.Notes, &p.TotalCents, &p.SentAt, &p.ViewedAt, &p.AcceptedAt, &p.AcceptedName, &p.AcceptedDoc,
		&p.DeclinedAt, &p.DeclineReason, &p.CreatedAt, &p.HasLink)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	p.Status = p.stored
	if (p.stored == "draft" || p.stored == "sent" || p.stored == "viewed") && p.ValidUntil < today() {
		p.Status = "expired"
	}
	p.Items = []ProposalItem{}
	return p, err
}

func proposalItems(ctx context.Context, q querier, id string) ([]ProposalItem, error) {
	rows, err := q.Query(ctx, `SELECT name, coalesce(description, ''), quantity::float8, unit_price_cents, discount_cents, total_cents
		FROM crm_proposal_items WHERE proposal_id = $1 ORDER BY position`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ProposalItem, error) {
		var it ProposalItem
		return it, r.Scan(&it.Name, &it.Description, &it.Quantity, &it.UnitPriceCents, &it.DiscountCents, &it.TotalCents)
	})
}

func getProposal(ctx context.Context, q querier, where string, args ...any) (Proposal, error) {
	p, err := scanProposal(q.QueryRow(ctx, `SELECT `+proposalCols+` FROM crm_proposals p WHERE `+where, args...))
	if err != nil {
		return p, err
	}
	p.Items, err = proposalItems(ctx, q, p.ID)
	return p, err
}

func (s *PgStore) Proposal(ctx context.Context, companyID, id string) (Proposal, error) {
	return getProposal(ctx, s.db, `p.company_id = $1 AND p.id = $2`, companyID, id)
}

func (s *PgStore) ProposalByToken(ctx context.Context, hash []byte) (Proposal, error) {
	return getProposal(ctx, s.db, `p.token_hash = $1`, hash)
}

func (s *PgStore) DealProposals(ctx context.Context, companyID, dealID string) ([]Proposal, error) {
	rows, err := s.db.Query(ctx, `SELECT `+proposalCols+` FROM crm_proposals p WHERE p.company_id = $1 AND p.deal_id = $2
		ORDER BY p.number DESC`, companyID, dealID)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Proposal, error) { return scanProposal(r) })
	if out == nil {
		out = []Proposal{}
	}
	return out, err
}

// NewProposal: what the person chooses when generating it.
type NewProposal struct {
	ValidDays    int    `json:"validDays"`
	PaymentTerms string `json:"paymentTerms"`
	Notes        string `json:"notes"`
}

func (s *PgStore) CreateProposal(ctx context.Context, companyID string, a Actor, dealID string, n NewProposal) (Proposal, error) {
	var id string
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		d, err := scanDeal(tx.QueryRow(ctx, dealSelect+` WHERE d.company_id = $1 AND d.id = $2 AND d.deleted_at IS NULL FOR UPDATE OF d`, companyID, dealID))
		if err != nil {
			return err
		}
		items, err := dealItems(ctx, tx, companyID, dealID)
		if err != nil {
			return err
		}
		var lines []ProposalItem
		for _, it := range items {
			lines = append(lines, ProposalItem{Name: it.Name, Quantity: it.Quantity, UnitPriceCents: it.UnitPriceCents, DiscountCents: it.DiscountCents, TotalCents: itemTotal(it)})
		}
		if len(lines) == 0 {
			// No products: one line with what is being sold and its value.
			lines = []ProposalItem{{Name: d.Title, Quantity: 1, UnitPriceCents: d.ValueCents, TotalCents: d.ValueCents}}
		}
		var total int64
		for _, l := range lines {
			total += l.TotalCents
		}
		client, cemail, cphone := d.Title, "", ""
		if d.Contact != nil {
			client, cemail, cphone = d.Contact.Name, d.Contact.Email, d.Contact.Phone
			if d.Organization != nil {
				client = d.Contact.Name + " · " + d.Organization.Name
			}
		} else if d.Organization != nil {
			client = d.Organization.Name
		}
		var number int
		if err := tx.QueryRow(ctx, `INSERT INTO crm_settings (company_id, proposal_seq) VALUES ($1, 1)
			ON CONFLICT (company_id) DO UPDATE SET proposal_seq = crm_settings.proposal_seq + 1 RETURNING proposal_seq`, companyID).Scan(&number); err != nil {
			return err
		}
		valid := time.Now().In(brt).AddDate(0, 0, n.ValidDays).Format(time.DateOnly)
		if err := tx.QueryRow(ctx, `INSERT INTO crm_proposals (company_id, deal_id, number, title, client_name, client_email, client_phone,
				valid_until, payment_terms, notes, total_cents, created_by)
			VALUES ($1, $2, $3, $4, $5, nullif($6, ''), nullif($7, ''), $8::date, nullif($9, ''), nullif($10, ''), $11, $12) RETURNING id::text`,
			companyID, dealID, number, d.Title, cut(client, 160), cemail, cphone, valid, n.PaymentTerms, n.Notes, total, nz(&a.UserID)).Scan(&id); err != nil {
			return err
		}
		for i, l := range lines {
			if _, err := tx.Exec(ctx, `INSERT INTO crm_proposal_items (proposal_id, position, name, quantity, unit_price_cents, discount_cents, total_cents)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, i, cut(l.Name, 200), l.Quantity, l.UnitPriceCents, l.DiscountCents, l.TotalCents); err != nil {
				return err
			}
		}
		return emit(ctx, tx, companyID, a, "deal", dealID, "proposal.created", map[string]any{"target": d.Title, "number": number, "proposalId": id, "totalCents": total})
	})
	if err != nil {
		return Proposal{}, err
	}
	return s.Proposal(ctx, companyID, id)
}

// ProposalChange: nil = keep. Terms and notes change only in drafts; the
// validity, until the client answers.
type ProposalChange struct {
	ValidUntil   *string `json:"validUntil"`
	PaymentTerms *string `json:"paymentTerms"`
	Notes        *string `json:"notes"`
}

func (s *PgStore) UpdateProposal(ctx context.Context, companyID, id string, c ProposalChange) error {
	tag, err := s.db.Exec(ctx, `UPDATE crm_proposals SET
			valid_until = coalesce($3::date, valid_until),
			payment_terms = CASE WHEN $4::text IS NULL THEN payment_terms ELSE nullif($4, '') END,
			notes = CASE WHEN $5::text IS NULL THEN notes ELSE nullif($5, '') END,
			updated_at = now()
		WHERE company_id = $1 AND id = $2 AND status IN ('draft', 'sent', 'viewed')`, companyID, id, c.ValidUntil, c.PaymentTerms, c.Notes)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotOpen
	}
	return err
}

func (s *PgStore) DeleteProposal(ctx context.Context, companyID, id string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM crm_proposals WHERE company_id = $1 AND id = $2 AND status = 'draft'`, companyID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotOpen
	}
	return err
}

// SetProposalLink gives the proposal a new public link (the old one stops
// working) and marks a draft as sent.
func (s *PgStore) SetProposalLink(ctx context.Context, companyID string, a Actor, id string, hash []byte, channel string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var dealID, title string
		var number int
		err := tx.QueryRow(ctx, `UPDATE crm_proposals SET token_hash = $3, status = CASE WHEN status = 'draft' THEN 'sent' ELSE status END,
				sent_at = coalesce(sent_at, now()), updated_at = now()
			WHERE company_id = $1 AND id = $2 AND status IN ('draft', 'sent', 'viewed', 'accepted', 'declined')
			RETURNING coalesce(deal_id::text, ''), title, number`, companyID, id, hash).Scan(&dealID, &title, &number)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if dealID == "" {
			return nil
		}
		return emit(ctx, tx, companyID, a, "deal", dealID, "proposal.sent", map[string]any{"target": title, "number": number, "proposalId": id, "channel": channel})
	})
}

// clientActor is how the client appears in the history.
func clientActor(p Proposal) Actor { return Actor{Name: p.ClientName + " (pelo link)"} }

// MarkProposalViewed records the client's first look.
func (s *PgStore) MarkProposalViewed(ctx context.Context, p Proposal) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE crm_proposals SET status = CASE WHEN status = 'sent' THEN 'viewed' ELSE status END,
			viewed_at = now(), updated_at = now() WHERE id = $1 AND viewed_at IS NULL`, p.ID)
		if err != nil || tag.RowsAffected() == 0 || p.DealID == "" {
			return err
		}
		return emit(ctx, tx, p.companyID, clientActor(p), "deal", p.DealID, "proposal.viewed", map[string]any{"target": p.Title, "number": p.Number, "proposalId": p.ID})
	})
}

// AnswerProposal is the client's decision. Only a proposal still open and in
// time can be answered.
func (s *PgStore) AnswerProposal(ctx context.Context, p Proposal, accept bool, name, doc, reason, ip, agent string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var q string
		args := []any{p.ID, today()}
		if accept {
			q = `UPDATE crm_proposals SET status = 'accepted', accepted_at = now(), accepted_name = $3, accepted_doc = $4,
				accepted_ip = nullif($5, '')::inet, accepted_agent = nullif($6, ''), updated_at = now()`
			args = append(args, name, doc, ip, cut(agent, 500))
		} else {
			q = `UPDATE crm_proposals SET status = 'declined', declined_at = now(), decline_reason = nullif($3, ''), updated_at = now()`
			args = append(args, reason)
		}
		tag, err := tx.Exec(ctx, q+` WHERE id = $1 AND status IN ('sent', 'viewed') AND valid_until >= $2::date`, args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotOpen
		}
		if p.DealID == "" {
			return nil
		}
		typ, data := "proposal.accepted", map[string]any{"target": p.Title, "number": p.Number, "proposalId": p.ID, "totalCents": p.TotalCents, "name": name}
		if !accept {
			typ, data = "proposal.declined", map[string]any{"target": p.Title, "number": p.Number, "proposalId": p.ID, "reason": reason}
		}
		return emit(ctx, tx, p.companyID, clientActor(p), "deal", p.DealID, typ, data)
	})
}

/* ── Service ────────────────────────────────────────────────────────────── */

// proposal loads a proposal the user may see: through its deal (sellers only
// reach their own); one whose deal was deleted is for managers.
func (s *Service) proposal(ctx context.Context, u auth.User, id string) (Proposal, error) {
	pg, err := s.pgStore()
	if err != nil {
		return Proposal{}, err
	}
	p, err := pg.Proposal(ctx, u.CompanyID, id)
	if err != nil {
		return p, err
	}
	if p.DealID == "" {
		if !seesAll(u) {
			return Proposal{}, ErrNotFound
		}
		return p, nil
	}
	if _, err := s.deal(ctx, u, p.DealID); err != nil {
		return Proposal{}, ErrNotFound
	}
	return p, nil
}

func (s *Service) DealProposals(ctx context.Context, u auth.User, dealID string) ([]Proposal, error) {
	if _, err := s.deal(ctx, u, dealID); err != nil {
		return nil, err
	}
	return s.pg.DealProposals(ctx, u.CompanyID, dealID)
}

func cleanTerms(terms, notes *string) error {
	if terms != nil {
		*terms = strings.TrimSpace(*terms)
		if utf8.RuneCountInString(*terms) > 1000 {
			return &FieldError{"paymentTerms", "Use até 1.000 caracteres."}
		}
	}
	if notes != nil {
		*notes = strings.TrimSpace(*notes)
		if utf8.RuneCountInString(*notes) > 4000 {
			return &FieldError{"notes", "Use até 4.000 caracteres."}
		}
	}
	return nil
}

func (s *Service) CreateProposal(ctx context.Context, u auth.User, dealID string, n NewProposal) (Proposal, error) {
	d, err := s.deal(ctx, u, dealID)
	if err != nil {
		return Proposal{}, err
	}
	if d.Status == StatusLost {
		return Proposal{}, &FieldError{"deal", "Essa negociação foi perdida. Reabra para gerar uma proposta."}
	}
	if n.ValidDays == 0 {
		n.ValidDays = 7
	}
	if n.ValidDays < 1 || n.ValidDays > 365 {
		return Proposal{}, &FieldError{"validDays", "A validade vai de 1 a 365 dias."}
	}
	if err := cleanTerms(&n.PaymentTerms, &n.Notes); err != nil {
		return Proposal{}, err
	}
	return s.pg.CreateProposal(ctx, u.CompanyID, actorOf(u), dealID, n)
}

func (s *Service) Proposal(ctx context.Context, u auth.User, id string) (Proposal, error) {
	return s.proposal(ctx, u, id)
}

func (s *Service) UpdateProposal(ctx context.Context, u auth.User, id string, c ProposalChange) (Proposal, error) {
	p, err := s.proposal(ctx, u, id)
	if err != nil {
		return Proposal{}, err
	}
	// Once the client has it, only the validity moves: the text they read stays.
	if (c.PaymentTerms != nil || c.Notes != nil) && p.stored != "draft" {
		return Proposal{}, &FieldError{"paymentTerms", "A proposta já foi enviada. Para mudar condições ou observações, gere uma nova."}
	}
	if c.ValidUntil != nil && (!validDate(*c.ValidUntil) || *c.ValidUntil < today()) {
		return Proposal{}, &FieldError{"validUntil", "Escolha uma data de hoje em diante."}
	}
	if err := cleanTerms(c.PaymentTerms, c.Notes); err != nil {
		return Proposal{}, err
	}
	if err := s.pg.UpdateProposal(ctx, u.CompanyID, id, c); err != nil {
		return Proposal{}, err
	}
	return s.pg.Proposal(ctx, u.CompanyID, id)
}

func (s *Service) DeleteProposal(ctx context.Context, u auth.User, id string) error {
	if _, err := s.proposal(ctx, u, id); err != nil {
		return err
	}
	return s.pg.DeleteProposal(ctx, u.CompanyID, id)
}

// ProposalSent is the link (shown to the person) and how it went out.
type ProposalSent struct {
	Link     string   `json:"link"`
	Proposal Proposal `json:"proposal"`
	Message  *Message `json:"message,omitempty"`
	// Warning: the link is ready, but WhatsApp or e-mail didn't deliver it.
	Warning string `json:"warning,omitempty"`
}

func (s *Service) proposalLink(token string) string {
	return strings.TrimRight(s.intCfg.AppURL, "/") + "/#/proposta/" + token
}

// SendProposal makes a fresh link and, for whatsapp or email, sends it to the
// client. channel: link | whatsapp | email.
func (s *Service) SendProposal(ctx context.Context, u auth.User, id, channel string) (ProposalSent, error) {
	p, err := s.proposal(ctx, u, id)
	if err != nil {
		return ProposalSent{}, err
	}
	if p.Status == "expired" {
		return ProposalSent{}, &FieldError{"validUntil", "Essa proposta venceu. Mude a validade antes de enviar."}
	}
	if channel != "link" && channel != "whatsapp" && channel != "email" {
		return ProposalSent{}, &FieldError{"channel", "Escolha como enviar."}
	}
	if (channel == "whatsapp" || channel == "email") && (p.Status == "accepted" || p.Status == "declined") {
		return ProposalSent{}, &FieldError{"channel", "O cliente já respondeu essa proposta."}
	}
	profile, err := s.pg.CompanyProfile(ctx, u.CompanyID)
	if err != nil {
		return ProposalSent{}, err
	}
	company := firstNonEmpty(profile.TradeName, profile.Name)
	first, _, _ := strings.Cut(strings.TrimSpace(p.ClientName), " ")
	var contact *Contact
	if p.DealID != "" {
		if d, err := s.pg.Deal(ctx, u.CompanyID, p.DealID); err == nil && d.Contact != nil {
			if c, err := s.store.Contact(ctx, u.CompanyID, d.Contact.ID); err == nil {
				contact = &c
			}
		}
	}
	// Check the channel can work before the link changes.
	switch channel {
	case "whatsapp":
		if contact == nil || contact.Phone == "" {
			return ProposalSent{}, &FieldError{"channel", "O cliente não tem telefone cadastrado."}
		}
		if with, err := s.conversationWith(ctx, u, contact.ID); err != nil {
			return ProposalSent{}, err
		} else if with != "" {
			return ProposalSent{}, &FieldError{"channel", "A conversa com este cliente está com " + with + "."}
		}
	case "email":
		if s.mailer == nil || !s.mailer.Enabled() {
			return ProposalSent{}, &FieldError{"channel", "O envio de e-mail não está configurado no servidor (SMTP)."}
		}
		if p.ClientEmail == "" && (contact == nil || contact.Email == "") {
			return ProposalSent{}, &FieldError{"channel", "O cliente não tem e-mail cadastrado."}
		}
	}
	token, hash := newToken()
	if err := s.pg.SetProposalLink(ctx, u.CompanyID, actorOf(u), id, hash, channel); err != nil {
		return ProposalSent{}, err
	}
	out := ProposalSent{Link: s.proposalLink(token)}
	text := fmt.Sprintf("Olá, %s! Segue a proposta nº %d da %s, válida até %s:\n%s", first, p.Number, company, brDate(p.ValidUntil), out.Link)
	switch channel {
	case "whatsapp":
		m, err := s.deliverWhatsApp(ctx, u.CompanyID, actorOf(u), u.ID, *contact, text)
		if err != nil {
			out.Warning = "O WhatsApp não enviou: " + autoErrText(err) + " Copie o link abaixo e mande por outro caminho."
		} else {
			out.Message = &m
			if m.Status == "failed" {
				out.Warning = "O WhatsApp não enviou: " + m.Error + " Copie o link abaixo e mande por outro caminho."
			}
		}
	case "email":
		to := firstNonEmpty(p.ClientEmail, contact.Email)
		subject := fmt.Sprintf("Proposta nº %d — %s", p.Number, company)
		body := text + "\n\nPara aceitar ou recusar, abra o link acima.\n\n" + u.Name + "\n" + company
		ctx2, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		if err := s.mailer.SendCRM(ctx2, to, u.Email, u.Name, subject, body); err != nil {
			s.log.Warn("proposal e-mail failed", "err", err)
			out.Warning = "Não conseguimos enviar o e-mail agora. Copie o link abaixo e mande por outro caminho."
		} else if contact != nil {
			_, _ = s.pg.InsertEmail(ctx, u.CompanyID, actorOf(u), contact.ID, to, subject, body, "sent", "")
		}
	}
	out.Proposal, err = s.pg.Proposal(ctx, u.CompanyID, id)
	return out, err
}

// brDate turns 2026-11-17 into 17/11/2026.
func brDate(d string) string {
	if t, err := time.Parse(time.DateOnly, d); err == nil {
		return t.Format("02/01/2006")
	}
	return d
}

/* ── Public page ────────────────────────────────────────────────────────── */

func tokenHash(token string) ([]byte, bool) {
	if len(token) < 16 || len(token) > 100 {
		return nil, false
	}
	sum := sha256.Sum256([]byte(token))
	return sum[:], true
}

// PublicProposal opens a proposal by its link. viewer: someone of the
// company signed in (their look doesn't count as the client's).
func (s *Service) PublicProposal(ctx context.Context, token string, viewer *auth.User) (PublicProposal, error) {
	pg, err := s.pgStore()
	if err != nil {
		return PublicProposal{}, err
	}
	hash, ok := tokenHash(token)
	if !ok {
		return PublicProposal{}, ErrNotFound
	}
	p, err := pg.ProposalByToken(ctx, hash)
	if err != nil {
		return PublicProposal{}, err
	}
	if viewer == nil || viewer.CompanyID != p.companyID {
		if err := pg.MarkProposalViewed(ctx, p); err != nil {
			return PublicProposal{}, err
		}
		if p.Status == "sent" {
			p.Status = "viewed"
		}
	}
	profile, err := pg.CompanyProfile(ctx, p.companyID)
	if err != nil {
		return PublicProposal{}, err
	}
	// The client doesn't need to see who in the company views or the internal links.
	p.DealID, p.HasLink, p.ViewedAt = "", true, nil
	return PublicProposal{Proposal: p, Company: profile}, nil
}

var cpfRe = regexp.MustCompile(`^\d{11}$`)

// ValidCPF checks a CPF's two check digits.
func ValidCPF(c string) bool {
	if !cpfRe.MatchString(c) || strings.Count(c, c[:1]) == 11 {
		return false
	}
	for _, n := range []int{9, 10} {
		sum := 0
		for i := 0; i < n; i++ {
			sum += int(c[i]-'0') * (n + 1 - i)
		}
		d := (sum * 10) % 11 % 10
		if d != int(c[n]-'0') {
			return false
		}
	}
	return true
}

// ProposalAnswer is what the client fills on the public page.
type ProposalAnswer struct {
	Accept bool   `json:"accept"`
	Name   string `json:"name"`
	// Document: e-mail or CPF.
	Document string `json:"document"`
	Terms    bool   `json:"terms"`
	Reason   string `json:"reason"`
}

func (s *Service) AnswerProposal(ctx context.Context, token string, a ProposalAnswer, ip, agent string) (PublicProposal, error) {
	pg, err := s.pgStore()
	if err != nil {
		return PublicProposal{}, err
	}
	hash, ok := tokenHash(token)
	if !ok {
		return PublicProposal{}, ErrNotFound
	}
	p, err := pg.ProposalByToken(ctx, hash)
	if err != nil {
		return PublicProposal{}, err
	}
	switch p.Status {
	case "expired":
		return PublicProposal{}, &FieldError{"status", "Esta proposta venceu em " + brDate(p.ValidUntil) + ". Peça uma nova a quem enviou."}
	case "accepted", "declined":
		return PublicProposal{}, &FieldError{"status", "Esta proposta já foi respondida."}
	case "draft":
		return PublicProposal{}, ErrNotFound
	}
	var name, doc, reason string
	if a.Accept {
		if name, err = cleanName(a.Name, 160, "name", "seu nome completo"); err != nil {
			return PublicProposal{}, err
		}
		doc = strings.TrimSpace(a.Document)
		if d := Digits(doc); len(d) == 11 && len(d) >= len(doc)-3 {
			if !ValidCPF(d) {
				return PublicProposal{}, &FieldError{"document", "CPF inválido. Confira os números."}
			}
			doc = d
		} else {
			e := &doc
			if err := email(&e); err != nil || e == nil || *e == "" {
				return PublicProposal{}, &FieldError{"document", "Digite seu e-mail ou CPF."}
			}
			doc = *e
		}
		if !a.Terms {
			return PublicProposal{}, &FieldError{"terms", "Para aceitar, confirme que leu e concorda com a proposta."}
		}
	} else {
		reason = strings.TrimSpace(a.Reason)
		if utf8.RuneCountInString(reason) > 1000 {
			return PublicProposal{}, &FieldError{"reason", "Use até 1.000 caracteres."}
		}
	}
	if err := pg.AnswerProposal(ctx, p, a.Accept, name, doc, reason, ip, agent); err != nil {
		if errors.Is(err, ErrNotOpen) {
			return PublicProposal{}, &FieldError{"status", "Esta proposta não pode mais ser respondida."}
		}
		return PublicProposal{}, err
	}
	return s.PublicProposal(ctx, token, &auth.User{CompanyID: p.companyID})
}

/* ── HTTP ───────────────────────────────────────────────────────────────── */

func (h *Handler) proposalRoutes(mux *http.ServeMux, handle func(string, httpx.HandlerFunc)) {
	handle("GET /api/crm/company-profile", h.companyProfile)
	handle("PUT /api/crm/company-profile", h.updateCompanyProfile)
	handle("GET /api/crm/deals/{id}/proposals", h.dealProposals)
	handle("POST /api/crm/deals/{id}/proposals", h.createProposal)
	handle("GET /api/crm/proposals/{id}", h.getProposal)
	handle("PATCH /api/crm/proposals/{id}", h.updateProposal)
	handle("DELETE /api/crm/proposals/{id}", h.deleteProposal)
	handle("POST /api/crm/proposals/{id}/send", h.sendProposal)

	// Public: the client opens the link without signing in.
	mux.Handle("GET /api/public/proposals/{token}", httpx.Handle(h.log, h.publicProposal))
	mux.Handle("POST /api/public/proposals/{token}/answer", httpx.Handle(h.log, h.answerProposal))
}

func (h *Handler) companyProfile(w http.ResponseWriter, r *http.Request) error {
	p, err := h.svc.CompanyProfile(r.Context(), actor(r))
	return write(w, http.StatusOK, "profile", p, err)
}

func (h *Handler) updateCompanyProfile(w http.ResponseWriter, r *http.Request) error {
	var in CompanyProfile
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.UpdateCompanyProfile(r.Context(), actor(r), in)
	return write(w, http.StatusOK, "profile", p, err)
}

func (h *Handler) dealProposals(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	ps, err := h.svc.DealProposals(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "proposals", ps, err)
}

func (h *Handler) createProposal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in NewProposal
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.CreateProposal(r.Context(), actor(r), id, in)
	return write(w, http.StatusCreated, "proposal", p, err)
}

func (h *Handler) getProposal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	p, err := h.svc.Proposal(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "proposal", p, err)
}

func (h *Handler) updateProposal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in ProposalChange
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.UpdateProposal(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "proposal", p, err)
}

func (h *Handler) deleteProposal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := h.svc.DeleteProposal(r.Context(), actor(r), id); err != nil {
		return mapErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) sendProposal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in struct {
		Channel string `json:"channel"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	out, err := h.svc.SendProposal(r.Context(), actor(r), id, in.Channel)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, out)
	return nil
}

var errProposalMissing = httpx.NewError(http.StatusNotFound, "not_found", "Não encontramos essa proposta. O link pode estar errado ou ter sido trocado por um novo.")

func (h *Handler) publicProposal(w http.ResponseWriter, r *http.Request) error {
	token := r.PathValue("token")
	if !h.hooks.Allow("proposal:" + httpx.ClientIP(r, h.auth.TrustProxy())) {
		return errHookBusy
	}
	var viewer *auth.User
	if u, ok := h.auth.Peek(w, r); ok {
		viewer = &u
	}
	p, err := h.svc.PublicProposal(r.Context(), token, viewer)
	if errors.Is(err, ErrNotFound) {
		return errProposalMissing
	}
	return write(w, http.StatusOK, "proposal", p, err)
}

func (h *Handler) answerProposal(w http.ResponseWriter, r *http.Request) error {
	token := r.PathValue("token")
	ip := httpx.ClientIP(r, h.auth.TrustProxy())
	if !h.hooks.Allow("proposal:" + ip) {
		return errHookBusy
	}
	var in ProposalAnswer
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.AnswerProposal(r.Context(), token, in, ip, r.UserAgent())
	if errors.Is(err, ErrNotFound) {
		return errProposalMissing
	}
	return write(w, http.StatusOK, "proposal", p, err)
}
