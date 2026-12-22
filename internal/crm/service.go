package crm

import (
	"context"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

type Service struct {
	store     Store
	cnpj      CNPJLookup
	enrichers []OrganizationEnricher
	log       *slog.Logger
	ints      IntegrationStore
	intCfg    IntegrationConfig
	sender    *sender
	msgs      MessageStore
	waCfg     WhatsAppConfig
	waha      *wahaClient
	// pg: the Postgres store, for the features that only it implements
	// (settings, tasks, products, reports…). Nil with test fakes.
	pg     *PgStore
	mailer Mailer
	google *googleAPI
	// autoWA limits the WhatsApp messages automations send, per company.
	autoWA *httpx.Limiter
	// ai is the assistant's model (nil: no AI on this server).
	ai AIModel
}

// NewService: cnpj may be nil (no lookup); every enricher runs on its own when
// an organization is saved.
func NewService(store Store, cnpj CNPJLookup, log *slog.Logger, enrichers ...OrganizationEnricher) *Service {
	s := &Service{store: store, cnpj: cnpj, enrichers: enrichers, log: log,
		autoWA: httpx.NewLimiter(time.Minute/autoWhatsAppPerMinute, autoWhatsAppPerMinute)}
	s.pg, _ = store.(*PgStore)
	return s
}

// Bootstrap is everything the CRM screens need to draw: funis, lists and people.
type Bootstrap struct {
	Pipelines   []Pipeline `json:"pipelines"`
	Sources     []Ref      `json:"sources"`
	LossReasons []Ref      `json:"lossReasons"`
	Users       []Person   `json:"users"`
	// SeesAll is false for sellers: they only see their own negotiations.
	SeesAll bool `json:"seesAll"`
	// WhatsApp: a connection is active, so conversations can be sent from the CRM.
	WhatsApp bool `json:"whatsapp"`
	// Email: e-mails can be sent from the CRM (SMTP configured).
	Email  bool          `json:"email"`
	Fields []CustomField `json:"fields"`
	Me     string        `json:"me"`
	// Google: my Google Agenda connection; GoogleUsers: who has one connected.
	Google      GoogleStatus `json:"google"`
	GoogleUsers []string     `json:"googleUsers"`
	// AI: the assistant is on for the company (the AI buttons show);
	// AIAvailable: the server has it, so admins can turn it on.
	AI          bool `json:"ai"`
	AIAvailable bool `json:"aiAvailable"`
}

func (s *Service) Bootstrap(ctx context.Context, u auth.User) (Bootstrap, error) {
	if err := s.store.EnsureDefaults(ctx, u.CompanyID); err != nil {
		return Bootstrap{}, err
	}
	var b Bootstrap
	var err error
	if b.Pipelines, err = s.store.Pipelines(ctx, u.CompanyID); err != nil {
		return b, err
	}
	if b.Sources, err = s.store.Sources(ctx, u.CompanyID); err != nil {
		return b, err
	}
	if b.LossReasons, err = s.store.LossReasons(ctx, u.CompanyID); err != nil {
		return b, err
	}
	if b.Users, err = s.store.Users(ctx, u.CompanyID); err != nil {
		return b, err
	}
	b.SeesAll = seesAll(u)
	b.Me = u.ID
	b.Email = s.mailer != nil && s.mailer.Enabled()
	b.Fields = []CustomField{}
	if s.pg != nil {
		if b.Fields, err = s.pg.CustomFields(ctx, u.CompanyID, ""); err != nil {
			return b, err
		}
	}
	b.GoogleUsers = []string{}
	if b.Google, err = s.GoogleStatus(ctx, u); err != nil {
		return b, err
	}
	if b.Google.Available {
		if b.GoogleUsers, err = s.pg.googleUsers(ctx, u.CompanyID); err != nil {
			return b, err
		}
	}
	if s.msgs != nil {
		active, err := s.msgs.ActiveWhatsApp(ctx, u.CompanyID)
		if err != nil {
			return b, err
		}
		b.WhatsApp = len(active) > 0
	}
	b.AIAvailable = s.ai != nil
	if b.AI, err = s.aiOn(ctx, u.CompanyID); err != nil {
		return b, err
	}
	return b, nil
}

func seesAll(u auth.User) bool { return u.Role == auth.RoleAdmin || u.Role == auth.RoleManager }

/* ── Negociações ────────────────────────────────────────────────────────── */

func (s *Service) Deals(ctx context.Context, u auth.User, f DealFilter) ([]Deal, error) {
	if !seesAll(u) {
		f.OwnerID = u.ID
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 500
	}
	f.Query = strings.TrimSpace(f.Query)
	return s.store.Deals(ctx, u.CompanyID, f)
}

// deal loads a deal the user may see: sellers only reach their own.
func (s *Service) deal(ctx context.Context, u auth.User, id string) (Deal, error) {
	d, err := s.store.Deal(ctx, u.CompanyID, id)
	if err != nil {
		return d, err
	}
	if !seesAll(u) && (d.Owner == nil || d.Owner.ID != u.ID) {
		return Deal{}, ErrNotFound
	}
	return d, nil
}

func (s *Service) Deal(ctx context.Context, u auth.User, id string) (Deal, error) {
	return s.deal(ctx, u, id)
}

func (s *Service) CreateDeal(ctx context.Context, u auth.User, n NewDeal) (Deal, error) {
	if n.Contact != nil {
		if err := normalizeContact(n.Contact, true); err != nil {
			return Deal{}, prefix("contact.", err)
		}
	}
	if n.Organization != nil {
		if err := normalizeOrganization(n.Organization, true); err != nil {
			return Deal{}, prefix("organization.", err)
		}
	}
	n.Title = collapse(n.Title)
	if n.Title == "" {
		// The quick create may skip the title: the client's name is a good one.
		switch {
		case n.Contact != nil && n.Contact.Name != nil:
			n.Title = *n.Contact.Name
		case n.Organization != nil && n.Organization.Name != nil:
			n.Title = *n.Organization.Name
		}
	}
	if n.Title == "" {
		return Deal{}, &FieldError{"title", "Dê um nome para a negociação ou escolha o cliente."}
	}
	if utf8.RuneCountInString(n.Title) > 160 {
		return Deal{}, &FieldError{"title", "Use até 160 caracteres."}
	}
	if n.ValueCents < 0 {
		return Deal{}, &FieldError{"valueCents", "O valor não pode ser negativo."}
	}
	if n.Rating < 0 || n.Rating > 5 {
		return Deal{}, &FieldError{"rating", "A qualificação vai de 0 a 5 estrelas."}
	}
	if n.ExpectedCloseOn != "" && !validDate(n.ExpectedCloseOn) {
		return Deal{}, &FieldError{"expectedCloseOn", "Data inválida."}
	}
	if !seesAll(u) || n.OwnerID == "" {
		n.OwnerID = u.ID
	}
	// What the quick create registers along the way belongs to the same person.
	if n.Contact != nil && (n.Contact.OwnerID == nil || *n.Contact.OwnerID == "") {
		n.Contact.OwnerID = &n.OwnerID
	}
	if n.Organization != nil && (n.Organization.OwnerID == nil || *n.Organization.OwnerID == "") {
		n.Organization.OwnerID = &n.OwnerID
	}
	for _, id := range []string{n.PipelineID, n.StageID, n.ContactID, n.OrganizationID, n.OwnerID, n.SourceID} {
		if id != "" && !IsID(id) {
			return Deal{}, ErrInvalidRef
		}
	}
	var err error
	if n.Custom, err = s.cleanCustom(ctx, u.CompanyID, "deal", n.Custom); err != nil {
		return Deal{}, err
	}
	if n.Contact != nil {
		if n.Contact.Custom, err = s.cleanCustom(ctx, u.CompanyID, "contact", n.Contact.Custom); err != nil {
			return Deal{}, err
		}
	}
	if n.Organization != nil {
		if n.Organization.Custom, err = s.cleanCustom(ctx, u.CompanyID, "organization", n.Organization.Custom); err != nil {
			return Deal{}, err
		}
	}
	if err := s.store.EnsureDefaults(ctx, u.CompanyID); err != nil {
		return Deal{}, err
	}
	d, err := s.store.CreateDeal(ctx, u.CompanyID, actorOf(u), n)
	if err == nil && n.Organization != nil && d.Organization != nil {
		s.enrichLater(u, d.Organization.ID)
	}
	return d, err
}

func (s *Service) UpdateDeal(ctx context.Context, u auth.User, id string, c DealChange) (Deal, error) {
	if _, err := s.deal(ctx, u, id); err != nil {
		return Deal{}, err
	}
	if c.Title != nil {
		t := collapse(*c.Title)
		if t == "" {
			return Deal{}, &FieldError{"title", "Dê um nome para a negociação."}
		}
		if utf8.RuneCountInString(t) > 160 {
			return Deal{}, &FieldError{"title", "Use até 160 caracteres."}
		}
		c.Title = &t
	}
	if c.ValueCents != nil && *c.ValueCents < 0 {
		return Deal{}, &FieldError{"valueCents", "O valor não pode ser negativo."}
	}
	if c.Rating != nil && (*c.Rating < 0 || *c.Rating > 5) {
		return Deal{}, &FieldError{"rating", "A qualificação vai de 0 a 5 estrelas."}
	}
	if c.ExpectedCloseOn != nil && *c.ExpectedCloseOn != "" && !validDate(*c.ExpectedCloseOn) {
		return Deal{}, &FieldError{"expectedCloseOn", "Data inválida."}
	}
	if c.OwnerID != nil && !seesAll(u) && *c.OwnerID != u.ID {
		return Deal{}, &FieldError{"ownerId", "Só gestores podem passar a negociação para outra pessoa."}
	}
	for _, p := range []*string{c.StageID, c.ContactID, c.OrganizationID, c.OwnerID, c.SourceID} {
		if p != nil && *p != "" && !IsID(*p) {
			return Deal{}, ErrInvalidRef
		}
	}
	if c.StageID != nil && *c.StageID == "" {
		return Deal{}, ErrInvalidRef
	}
	var err error
	if c.Custom, err = s.cleanCustom(ctx, u.CompanyID, "deal", c.Custom); err != nil {
		return Deal{}, err
	}
	return s.store.UpdateDeal(ctx, u.CompanyID, actorOf(u), id, c)
}

func (s *Service) Win(ctx context.Context, u auth.User, id string) (Deal, error) {
	if _, err := s.deal(ctx, u, id); err != nil {
		return Deal{}, err
	}
	return s.store.SetDealStatus(ctx, u.CompanyID, actorOf(u), id, StatusWon, "", "")
}

func (s *Service) Lose(ctx context.Context, u auth.User, id, reasonID, note string) (Deal, error) {
	if _, err := s.deal(ctx, u, id); err != nil {
		return Deal{}, err
	}
	if reasonID != "" && !IsID(reasonID) {
		return Deal{}, ErrInvalidRef
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > 2000 {
		return Deal{}, &FieldError{"note", "Use até 2000 caracteres."}
	}
	return s.store.SetDealStatus(ctx, u.CompanyID, actorOf(u), id, StatusLost, reasonID, note)
}

func (s *Service) Reopen(ctx context.Context, u auth.User, id string) (Deal, error) {
	if _, err := s.deal(ctx, u, id); err != nil {
		return Deal{}, err
	}
	return s.store.SetDealStatus(ctx, u.CompanyID, actorOf(u), id, StatusOpen, "", "")
}

// SetDealDeleted moves a deal to the trash (or back, for "Desfazer").
// Sellers only touch their own deals.
func (s *Service) SetDealDeleted(ctx context.Context, u auth.User, id string, deleted bool) error {
	owner := ""
	if !seesAll(u) {
		owner = u.ID
	}
	return s.store.SetDealDeleted(ctx, u.CompanyID, actorOf(u), id, deleted, owner)
}

/* ── Contatos e empresas ────────────────────────────────────────────────── */

func (s *Service) Contacts(ctx context.Context, u auth.User, f ListFilter) ([]Contact, error) {
	f.Query = strings.TrimSpace(f.Query)
	f.Offset = max(f.Offset, 0)
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 100
	}
	return s.store.Contacts(ctx, u.CompanyID, f)
}

func (s *Service) Contact(ctx context.Context, u auth.User, id string) (Contact, error) {
	return s.store.Contact(ctx, u.CompanyID, id)
}

func (s *Service) CreateContact(ctx context.Context, u auth.User, f ContactFields) (Contact, error) {
	if err := normalizeContact(&f, true); err != nil {
		return Contact{}, err
	}
	if f.OwnerID == nil || *f.OwnerID == "" {
		f.OwnerID = &u.ID
	}
	var err error
	if f.Custom, err = s.cleanCustom(ctx, u.CompanyID, "contact", f.Custom); err != nil {
		return Contact{}, err
	}
	return s.store.CreateContact(ctx, u.CompanyID, actorOf(u), f)
}

func (s *Service) UpdateContact(ctx context.Context, u auth.User, id string, f ContactFields) (Contact, error) {
	if err := normalizeContact(&f, false); err != nil {
		return Contact{}, err
	}
	var err error
	if f.Custom, err = s.cleanCustom(ctx, u.CompanyID, "contact", f.Custom); err != nil {
		return Contact{}, err
	}
	return s.store.UpdateContact(ctx, u.CompanyID, actorOf(u), id, f)
}

func (s *Service) SetContactDeleted(ctx context.Context, u auth.User, id string, deleted bool) error {
	return s.store.SetContactDeleted(ctx, u.CompanyID, actorOf(u), id, deleted)
}

func (s *Service) Organizations(ctx context.Context, u auth.User, f ListFilter) ([]Organization, error) {
	f.Query = strings.TrimSpace(f.Query)
	f.Offset = max(f.Offset, 0)
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 100
	}
	return s.store.Organizations(ctx, u.CompanyID, f)
}

func (s *Service) Organization(ctx context.Context, u auth.User, id string) (Organization, error) {
	return s.store.Organization(ctx, u.CompanyID, id)
}

func (s *Service) CreateOrganization(ctx context.Context, u auth.User, f OrganizationFields) (Organization, error) {
	if err := normalizeOrganization(&f, true); err != nil {
		return Organization{}, err
	}
	if f.OwnerID == nil || *f.OwnerID == "" {
		f.OwnerID = &u.ID
	}
	var err error
	if f.Custom, err = s.cleanCustom(ctx, u.CompanyID, "organization", f.Custom); err != nil {
		return Organization{}, err
	}
	o, err := s.store.CreateOrganization(ctx, u.CompanyID, actorOf(u), f)
	if err == nil {
		s.enrichLater(u, o.ID)
	}
	return o, err
}

func (s *Service) UpdateOrganization(ctx context.Context, u auth.User, id string, f OrganizationFields) (Organization, error) {
	if err := normalizeOrganization(&f, false); err != nil {
		return Organization{}, err
	}
	var err error
	if f.Custom, err = s.cleanCustom(ctx, u.CompanyID, "organization", f.Custom); err != nil {
		return Organization{}, err
	}
	o, err := s.store.UpdateOrganization(ctx, u.CompanyID, actorOf(u), id, f)
	if err == nil && f.CNPJ != nil && *f.CNPJ != "" {
		s.enrichLater(u, o.ID)
	}
	return o, err
}

func (s *Service) SetOrganizationDeleted(ctx context.Context, u auth.User, id string, deleted bool) error {
	return s.store.SetOrganizationDeleted(ctx, u.CompanyID, actorOf(u), id, deleted)
}

/* ── Histórico e anotações ──────────────────────────────────────────────── */

// Timeline is a record's history (events) and its notes.
type Timeline struct {
	Events []Event `json:"events"`
	Notes  []Note  `json:"notes"`
}

func (s *Service) canSee(ctx context.Context, u auth.User, entityType, id string) error {
	switch entityType {
	case "deal":
		_, err := s.deal(ctx, u, id)
		return err
	case "contact":
		_, err := s.store.Contact(ctx, u.CompanyID, id)
		return err
	case "organization":
		_, err := s.store.Organization(ctx, u.CompanyID, id)
		return err
	}
	return ErrNotFound
}

func (s *Service) Timeline(ctx context.Context, u auth.User, entityType, id string) (Timeline, error) {
	if err := s.canSee(ctx, u, entityType, id); err != nil {
		return Timeline{}, err
	}
	ev, err := s.store.Events(ctx, u.CompanyID, entityType, id)
	if err != nil {
		return Timeline{}, err
	}
	notes, err := s.store.Notes(ctx, u.CompanyID, entityType, id)
	return Timeline{Events: ev, Notes: notes}, err
}

func (s *Service) AddNote(ctx context.Context, u auth.User, entityType, id, body string) (Note, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return Note{}, &FieldError{"body", "Escreva a anotação."}
	}
	if utf8.RuneCountInString(body) > 20000 {
		return Note{}, &FieldError{"body", "A anotação ficou grande demais."}
	}
	if err := s.canSee(ctx, u, entityType, id); err != nil {
		return Note{}, err
	}
	return s.store.AddNote(ctx, u.CompanyID, actorOf(u), entityType, id, body)
}

/* ── CNPJ ───────────────────────────────────────────────────────────────── */

func (s *Service) LookupCNPJ(ctx context.Context, u auth.User, raw string) (CNPJInfo, error) {
	c := Digits(raw)
	if !ValidCNPJ(c) {
		return CNPJInfo{}, &FieldError{"cnpj", "Confira o CNPJ: os números não batem."}
	}
	if !s.receitaOn(ctx, u.CompanyID) {
		return CNPJInfo{}, errReceitaOff
	}
	if s.cnpj == nil {
		return CNPJInfo{}, ErrNotFound
	}
	return s.cnpj.Lookup(ctx, c)
}

/* ── Normalização e validação ───────────────────────────────────────────── */

var (
	idRe    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	dateRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	stateRe = regexp.MustCompile(`^[A-Z]{2}$`)
)

func IsID(s string) bool { return idRe.MatchString(s) }

func validDate(s string) bool {
	if !dateRe.MatchString(s) {
		return false
	}
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}

// Digits keeps only 0-9: "(11) 98888-7777" → "11988887777".
func Digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// collapse trims and squeezes inner whitespace.
func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

// NormalizePhone: digits only, 8–15 of them. A leading 0 (trunk prefix) goes away.
func NormalizePhone(s string) (string, bool) {
	d := strings.TrimLeft(Digits(s), "0")
	if d == "" {
		return "", true
	}
	return d, len(d) >= 8 && len(d) <= 15
}

// ValidCNPJ checks the two check digits.
func ValidCNPJ(c string) bool {
	if len(c) != 14 || strings.Count(c, string(c[0])) == 14 {
		return false
	}
	check := func(n int) byte {
		weights := []int{6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}[13-n:]
		sum := 0
		for i := 0; i < n; i++ {
			sum += int(c[i]-'0') * weights[i]
		}
		r := sum % 11
		if r < 2 {
			return '0'
		}
		return byte('0' + 11 - r)
	}
	return c[12] == check(12) && c[13] == check(13)
}

// text normalizes an optional text field in place, enforcing a max length.
func text(p **string, field string, max int) error {
	if *p == nil {
		return nil
	}
	v := strings.TrimSpace(**p)
	if utf8.RuneCountInString(v) > max {
		return &FieldError{field, "Texto longo demais."}
	}
	*p = &v
	return nil
}

func name(p **string, required bool, field, what string) error {
	if *p == nil {
		if required {
			return &FieldError{field, "Digite o nome " + what + "."}
		}
		return nil
	}
	v := collapse(**p)
	if v == "" {
		return &FieldError{field, "Digite o nome " + what + "."}
	}
	if utf8.RuneCountInString(v) > 160 {
		return &FieldError{field, "Use até 160 caracteres."}
	}
	*p = &v
	return nil
}

func email(p **string) error {
	if *p == nil {
		return nil
	}
	v := strings.ToLower(strings.TrimSpace(**p))
	if v != "" {
		a, err := mail.ParseAddress(v)
		if err != nil || a.Address != v || !strings.Contains(v[strings.IndexByte(v, '@'):], ".") {
			return &FieldError{"email", "Confira o e-mail."}
		}
	}
	*p = &v
	return nil
}

func phone(p **string) error {
	if *p == nil {
		return nil
	}
	v, ok := NormalizePhone(**p)
	if !ok {
		return &FieldError{"phone", "Confira o telefone: use DDD + número."}
	}
	*p = &v
	return nil
}

func ref(p *string) error {
	if p != nil && *p != "" && !IsID(*p) {
		return ErrInvalidRef
	}
	return nil
}

func normalizeContact(f *ContactFields, creating bool) error {
	if err := name(&f.Name, creating, "name", "do contato"); err != nil {
		return err
	}
	if err := email(&f.Email); err != nil {
		return err
	}
	if err := phone(&f.Phone); err != nil {
		return err
	}
	if err := text(&f.JobTitle, "jobTitle", 120); err != nil {
		return err
	}
	if err := ref(f.OrganizationID); err != nil {
		return err
	}
	return ref(f.OwnerID)
}

func normalizeOrganization(f *OrganizationFields, creating bool) error {
	if err := name(&f.Name, creating, "name", "da empresa"); err != nil {
		return err
	}
	if f.CNPJ != nil {
		c := Digits(*f.CNPJ)
		if c != "" && !ValidCNPJ(c) {
			return &FieldError{"cnpj", "Confira o CNPJ: os números não batem."}
		}
		f.CNPJ = &c
	}
	if err := email(&f.Email); err != nil {
		return err
	}
	if err := phone(&f.Phone); err != nil {
		return err
	}
	if f.State != nil {
		v := strings.ToUpper(strings.TrimSpace(*f.State))
		if v != "" && !stateRe.MatchString(v) {
			return &FieldError{"state", "Use a sigla do estado, como SP."}
		}
		f.State = &v
	}
	if f.Website != nil {
		v := strings.TrimSpace(*f.Website)
		if strings.IndexFunc(v, unicode.IsSpace) >= 0 {
			return &FieldError{"website", "Confira o site."}
		}
		f.Website = &v
	}
	for _, t := range []struct {
		p     **string
		field string
		max   int
	}{{&f.LegalName, "legalName", 200}, {&f.Website, "website", 200}, {&f.Segment, "segment", 160}, {&f.Address, "address", 300}, {&f.City, "city", 120}} {
		if err := text(t.p, t.field, t.max); err != nil {
			return err
		}
	}
	return ref(f.OwnerID)
}

func prefix(p string, err error) error {
	if fe, ok := err.(*FieldError); ok {
		return &FieldError{p + fe.Field, fe.Message}
	}
	return err
}
