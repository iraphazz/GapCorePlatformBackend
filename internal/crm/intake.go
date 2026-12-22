package crm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Intake is how data from outside enters the CRM — a form posting to a link,
// a spreadsheet, another CRM, any system. One record becomes (or updates) a
// contact, its company, and optionally a negotiation and a note.
//
// The rules that make it safe for anyone to plug things in:
//   - fields are recognized by name in Portuguese or English ("telefone",
//     "phone", "whatsapp", "celular"… are all the phone);
//   - an existing client is found (external id, phone, e-mail, CNPJ, company
//     name) and updated instead of duplicated;
//   - only empty fields are filled — what a person typed is never overwritten;
//   - nothing is lost: fields with no place go into a note.

// Target is a CRM field an incoming value can go to.
type Target string

const (
	TName       Target = "name"
	TPhone      Target = "phone"
	TEmail      Target = "email"
	TJobTitle   Target = "jobTitle"
	TCompany    Target = "company"
	TCNPJ       Target = "cnpj"
	TTitle      Target = "title"
	TValue      Target = "value"
	TNote       Target = "note"
	TExternalID Target = "externalId"
	TIgnore     Target = "ignore"
	tFirstName  Target = "firstName"
	tLastName   Target = "lastName"
)

// Targets lists what the mapping screen offers, in order.
var Targets = []Target{TName, TPhone, TEmail, TCompany, TCNPJ, TJobTitle, TTitle, TValue, TNote, TExternalID, TIgnore}

// synonyms: normalized field name → target.
var synonyms = func() map[string]Target {
	m := map[string]Target{}
	add := func(t Target, names ...string) {
		for _, n := range names {
			m[n] = t
		}
	}
	add(TName, "nome", "name", "nomecompleto", "fullname", "cliente", "contato", "nomedocliente", "nomecliente", "lead",
		"leadname", "contactname", "contato_nome", "seunome", "yourname", "nomecontato", "responsavel")
	add(tFirstName, "firstname", "primeironome", "givenname")
	add(tLastName, "lastname", "sobrenome", "surname", "familyname")
	add(TPhone, "telefone", "phone", "celular", "whatsapp", "whats", "zap", "fone", "tel", "mobile", "phonenumber",
		"telefonecelular", "numero", "contactphone", "seutelefone", "seuwhatsapp", "cel", "mobilephone", "telefone1")
	add(TEmail, "email", "mail", "emailaddress", "correio", "seuemail", "contactemail", "email1")
	add(TJobTitle, "cargo", "jobtitle", "funcao", "position", "role", "title_job")
	add(TCompany, "empresa", "company", "organizacao", "organization", "companyname", "nomedaempresa", "razaosocial",
		"negocio_empresa", "loja", "estabelecimento", "organizationname")
	add(TCNPJ, "cnpj", "cnpjdaempresa", "documentoempresa")
	add(TTitle, "titulo", "title", "assunto", "subject", "produto", "product", "interesse", "servico", "service",
		"negocio", "negociacao", "dealname", "oportunidade", "deal", "pedido", "dealtitle")
	add(TValue, "valor", "value", "amount", "preco", "price", "orcamento", "total", "valordanegociacao", "dealvalue", "budget")
	add(TNote, "mensagem", "message", "msg", "observacao", "observacoes", "obs", "comentario", "comentarios", "comment",
		"comments", "notes", "note", "nota", "anotacao", "anotacoes", "descricao", "description", "duvida", "texto", "body")
	add(TExternalID, "id", "externalid", "leadid", "codigo", "code", "contactid", "uuid")
	return m
}()

// NormalizeKey: "Seu E-mail" → "seuemail", "Telefone (WhatsApp)" → "telefonewhatsapp".
func NormalizeKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		r = unaccent(r)
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func unaccent(r rune) rune {
	switch r {
	case 'á', 'à', 'â', 'ã', 'ä':
		return 'a'
	case 'é', 'è', 'ê', 'ë':
		return 'e'
	case 'í', 'ì', 'î', 'ï':
		return 'i'
	case 'ó', 'ò', 'ô', 'õ', 'ö':
		return 'o'
	case 'ú', 'ù', 'û', 'ü':
		return 'u'
	case 'ç':
		return 'c'
	case 'ñ':
		return 'n'
	}
	return r
}

// Guess says which CRM field a source field most likely is ("" = none).
// For "contact.phone" it tries "contactphone", then "phone".
func Guess(key string) Target {
	if t, ok := synonyms[NormalizeKey(key)]; ok {
		return t
	}
	parts := strings.FieldsFunc(key, func(r rune) bool { return r == '.' || r == '/' || r == '[' || r == ']' })
	if len(parts) > 1 {
		if t, ok := synonyms[NormalizeKey(parts[len(parts)-1])]; ok {
			return t
		}
	}
	// Contains checks for long, descriptive form labels ("Qual o seu telefone?").
	n := NormalizeKey(key)
	for _, probe := range []struct {
		word string
		t    Target
	}{{"whatsapp", TPhone}, {"telefone", TPhone}, {"celular", TPhone}, {"email", TEmail}, {"cnpj", TCNPJ}, {"empresa", TCompany}, {"mensagem", TNote}, {"valor", TValue},
		{"orcamento", TValue}, {"preco", TValue}, {"cargo", TJobTitle}} {
		if len(n) > len(probe.word) && strings.Contains(n, probe.word) {
			return probe.t
		}
	}
	return ""
}

// Flatten turns a decoded payload into "a.b.c" → text. Arrays of scalars are
// joined; arrays of objects are indexed ("items.0.name").
func Flatten(v any) map[string]string {
	out := map[string]string{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				p := k
				if prefix != "" {
					p = prefix + "." + k
				}
				walk(p, val)
			}
		case []any:
			scalars := []string{}
			for i, val := range x {
				switch val.(type) {
				case map[string]any, []any:
					walk(fmt.Sprintf("%s.%d", prefix, i), val)
				default:
					scalars = append(scalars, scalar(val))
				}
			}
			if len(scalars) > 0 && prefix != "" {
				out[prefix] = strings.Join(scalars, ", ")
			}
		default:
			if prefix != "" {
				if s := scalar(x); s != "" {
					out[prefix] = s
				}
			}
		}
	}
	walk("", v)
	return out
}

func scalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "sim"
		}
		return "não"
	case json.Number:
		return x.String()
	}
	return fmt.Sprint(v)
}

// ParsePayload reads JSON (object or list of objects) or a URL-encoded form.
// parseMultipart reads the text fields of a form; attached files are skipped.
func parseMultipart(contentType string, body []byte) ([]map[string]string, error) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		return nil, fmt.Errorf("multipart without boundary")
	}
	m := map[string]string{}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if p.FormName() == "" || p.FileName() != "" {
			continue
		}
		v, err := io.ReadAll(p)
		if err != nil {
			return nil, err
		}
		text := strings.TrimSpace(string(v))
		if cur := m[p.FormName()]; cur != "" {
			text = cur + ", " + text
		}
		m[p.FormName()] = text
	}
	return []map[string]string{m}, nil
}

func ParsePayload(contentType string, body []byte) ([]map[string]string, error) {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "multipart/form-data") {
		return parseMultipart(contentType, body)
	}
	trimmed := strings.TrimSpace(string(body))
	if strings.Contains(ct, "application/x-www-form-urlencoded") || (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") && strings.Contains(trimmed, "=")) {
		vals, err := url.ParseQuery(trimmed)
		if err != nil {
			return nil, err
		}
		m := map[string]string{}
		for k, v := range vals {
			m[k] = strings.TrimSpace(strings.Join(v, ", "))
		}
		return []map[string]string{m}, nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case []any:
		out := []map[string]string{}
		for _, item := range x {
			if obj, ok := item.(map[string]any); ok {
				out = append(out, Flatten(obj))
			}
		}
		return out, nil
	case map[string]any:
		// Common envelopes: {"data": {...}}, {"lead": {...}}, {"contact": {...}} stay flattened
		// with their prefix; Guess looks at the last segment, so they still map.
		return []map[string]string{Flatten(x)}, nil
	}
	return nil, fmt.Errorf("unsupported payload")
}

// Record is one incoming client, already mapped to CRM fields.
type Record struct {
	Name       string `json:"name"`
	Phone      string `json:"phone"`
	Email      string `json:"email"`
	JobTitle   string `json:"jobTitle"`
	Company    string `json:"company"`
	CNPJ       string `json:"cnpj"`
	Title      string `json:"title"`
	Value      string `json:"value"` // "R$ 1.234,56", "1234.56"…
	Note       string `json:"note"`
	ExternalID string `json:"externalId"`
}

// MapFields applies the custom mapping (source key → target) and then the
// automatic guess. Fields with no target are kept as "Label: value" lines in
// the note.
func MapFields(flat map[string]string, custom map[string]string) (Record, map[string]Target) {
	var r Record
	used := map[string]Target{}
	var first, last string
	extra := []string{}
	keys := make([]string, 0, len(flat))
	for k := range flat {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := flat[k]
		t := Target(custom[k])
		if t == "" {
			t = Guess(k)
		}
		used[k] = t
		set := func(dst *string) {
			if *dst == "" {
				*dst = v
			} else if t == TNote {
				*dst += "\n" + v
			}
		}
		switch t {
		case TName:
			set(&r.Name)
		case tFirstName:
			first = v
		case tLastName:
			last = v
		case TPhone:
			set(&r.Phone)
		case TEmail:
			set(&r.Email)
		case TJobTitle:
			set(&r.JobTitle)
		case TCompany:
			set(&r.Company)
		case TCNPJ:
			set(&r.CNPJ)
		case TTitle:
			set(&r.Title)
		case TValue:
			set(&r.Value)
		case TNote:
			set(&r.Note)
		case TExternalID:
			set(&r.ExternalID)
		case TIgnore:
		default:
			used[k] = ""
			extra = append(extra, prettyKey(k)+": "+v)
		}
	}
	if r.Name == "" && (first != "" || last != "") {
		r.Name = strings.TrimSpace(first + " " + last)
	}
	if len(extra) > 0 {
		if r.Note != "" {
			r.Note += "\n\n"
		}
		r.Note += strings.Join(extra, "\n")
	}
	return r, used
}

func prettyKey(k string) string {
	k = strings.NewReplacer("_", " ", ".", " › ", "-", " ").Replace(k)
	if k == "" {
		return k
	}
	r := []rune(k)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// ParseMoney reads "R$ 1.234,56", "1234,56", "1234.56", "1.234" or 1500 into cents.
func ParseMoney(s string) (int64, bool) {
	s = strings.TrimSpace(strings.NewReplacer("R$", "", "r$", "", "BRL", "", " ", "", " ", "").Replace(s))
	if s == "" {
		return 0, false
	}
	lastComma, lastDot := strings.LastIndex(s, ","), strings.LastIndex(s, ".")
	switch {
	case lastComma > lastDot: // 1.234,56 → decimal comma
		s = strings.ReplaceAll(s, ".", "")
		s = strings.Replace(s, ",", ".", 1)
	case lastDot > lastComma && lastComma >= 0: // 1,234.56
		s = strings.ReplaceAll(s, ",", "")
	case lastDot >= 0 && lastComma < 0:
		// "1.234" (thousands) vs "12.5" (decimal): three digits after the dot = thousands.
		if len(s)-lastDot-1 == 3 && strings.Count(s, ".") >= 1 {
			s = strings.ReplaceAll(s, ".", "")
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 || f > 1e12 {
		return 0, false
	}
	return int64(math.Round(f * 100)), true
}

// IntakeOptions say what a source does with each record.
type IntakeOptions struct {
	Provider   string // stable id for external refs, e.g. "int:<uuid>" or "planilha"
	SourceName string // shown in history and in "preenchido por"
	CreateDeal bool
	StageID    string
	SourceID   string
	OwnerID    string
}

// IntakeResult tells what one record did.
type IntakeResult struct {
	ContactID      string `json:"contactId,omitempty"`
	ContactName    string `json:"contactName,omitempty"`
	OrganizationID string `json:"organizationId,omitempty"`
	DealID         string `json:"dealId,omitempty"`
	ContactCreated bool   `json:"contactCreated"`
	OrgCreated     bool   `json:"organizationCreated"`
	DealCreated    bool   `json:"dealCreated"`
	Filled         int    `json:"filled"` // empty fields completed on existing records
}

// clean normalizes a record; bad phones/e-mails go to the note instead of failing.
func (r *Record) clean() (valueCents int64, err error) {
	r.Name = collapse(r.Name)
	r.Company = collapse(r.Company)
	r.Title = collapse(r.Title)
	r.JobTitle = collapse(r.JobTitle)
	r.ExternalID = strings.TrimSpace(r.ExternalID)
	notes := []string{}
	if r.Phone != "" {
		if p, ok := NormalizePhone(r.Phone); ok {
			r.Phone = p
		} else {
			notes = append(notes, "Telefone informado: "+r.Phone)
			r.Phone = ""
		}
	}
	if r.Email != "" {
		e := &r.Email
		if err := email(&e); err != nil || *e == "" {
			notes = append(notes, "E-mail informado: "+r.Email)
			r.Email = ""
		} else {
			r.Email = *e
		}
	}
	if r.CNPJ != "" {
		c := Digits(r.CNPJ)
		if ValidCNPJ(c) {
			r.CNPJ = c
		} else {
			notes = append(notes, "CNPJ informado: "+r.CNPJ)
			r.CNPJ = ""
		}
	}
	if r.Value != "" {
		v, ok := ParseMoney(r.Value)
		if ok {
			valueCents = v
		} else {
			notes = append(notes, "Valor informado: "+r.Value)
		}
	}
	if len(notes) > 0 {
		if r.Note != "" {
			r.Note += "\n"
		}
		r.Note += strings.Join(notes, "\n")
	}
	r.Note = strings.TrimSpace(r.Note)
	if len([]rune(r.Note)) > 20000 {
		r.Note = string([]rune(r.Note)[:20000])
	}
	for _, f := range []*string{&r.Name, &r.Company, &r.Title} {
		if rs := []rune(*f); len(rs) > 160 {
			*f = string(rs[:160])
		}
	}
	if r.Name == "" {
		switch {
		case r.Company != "":
			r.Name = r.Company
		case r.Email != "":
			r.Name = r.Email
		case r.Phone != "":
			r.Name = r.Phone
		}
	}
	if r.Name == "" && r.CNPJ == "" {
		return 0, &FieldError{"name", "Sem nome, telefone, e-mail ou empresa para identificar o cliente."}
	}
	return valueCents, nil
}

// Intake brings one record in.
func (s *Service) Intake(ctx context.Context, companyID string, o IntakeOptions, r Record) (IntakeResult, error) {
	value, err := r.clean()
	if err != nil {
		return IntakeResult{}, err
	}
	if err := s.store.EnsureDefaults(ctx, companyID); err != nil {
		return IntakeResult{}, err
	}
	res, err := s.store.Intake(ctx, companyID, o, r, value)
	if err == nil && res.OrganizationID != "" && r.CNPJ != "" && s.receitaOn(ctx, companyID) {
		s.enrichCompanyLater(companyID, res.OrganizationID)
	}
	return res, err
}
