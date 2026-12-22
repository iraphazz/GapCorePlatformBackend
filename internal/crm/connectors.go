package crm

// Conectores do catálogo de integrações:
//   - meta_leads: leads dos anúncios do Facebook e Instagram (webhook da Meta)
//   - calendar:   as tarefas do CRM no Google Agenda / Outlook / iPhone (link ICS)
//   - gsheet:     uma planilha (Google Planilhas ou CSV publicado) sincronizada
//   - notes_in:   anotações de outros apps (Notion, Google Keep…) no histórico
//   - email_in:   e-mails trocados com o cliente (Gmail, Outlook…) no histórico
//   - site:       métricas do site (visitas, páginas, de onde vieram)
// Every one of them is set up with a link or a pasted URL: no passwords.

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

const (
	KindMetaLeads = "meta_leads"
	KindCalendar  = "calendar"
	KindSheet     = "gsheet"
	KindNotesIn   = "notes_in"
	KindEmailIn   = "email_in"
	KindSite      = "site"
)

// tokenKinds receive by link; the link is shown once (and can be renewed).
var tokenKinds = map[string]bool{KindWebhookIn: true, KindMetaLeads: true, KindCalendar: true, KindNotesIn: true, KindEmailIn: true, KindSite: true}

func (s *Service) linkFor(kind, token string) string {
	if kind == KindCalendar {
		return strings.TrimRight(s.intCfg.AppURL, "/") + "/api/calendar/" + token
	}
	return s.hookBase() + token
}

// createConnector handles the catalog kinds of this file.
func (s *Service) createConnector(ctx context.Context, u auth.User, n NewIntegration) (Created, error) {
	in := Integration{Kind: n.Kind, Name: n.Name, Status: "active"}
	cfg, err := s.cleanConnectorConfig(ctx, u, n.Kind, n.Config, nil)
	if err != nil {
		return Created{}, err
	}
	in.Config = cfg
	var hash []byte
	var link string
	if tokenKinds[n.Kind] {
		token, h := newToken()
		hash, in.TokenHint = h, token[len(token)-4:]
		link = s.linkFor(n.Kind, token)
	}
	created, err := s.ints.CreateIntegration(ctx, u.CompanyID, u.ID, in, hash)
	if err != nil {
		return Created{}, err
	}
	if n.Kind == KindSheet {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if _, err := s.syncSheet(ctx, created); err != nil {
				s.log.Warn("first sheet sync failed", "err", err)
			}
		}()
	}
	return Created{Integration: created, Link: link}, nil
}

func cfgBool(c map[string]any, k string, def bool) bool {
	if v, ok := c[k].(bool); ok {
		return v
	}
	return def
}

// cleanConnectorConfig validates the settings of each kind. cur is the stored
// config on an update (secrets not resent are kept).
func (s *Service) cleanConnectorConfig(ctx context.Context, u auth.User, kind string, c, cur map[string]any) (map[string]any, error) {
	if c == nil {
		c = map[string]any{}
	}
	switch kind {
	case KindMetaLeads, KindSheet, KindNotesIn, KindEmailIn:
		base, err := cleanInConfig(c)
		if err != nil {
			return nil, err
		}
		if kind == KindNotesIn || kind == KindEmailIn {
			base["createDeal"] = cfgBool(c, "createDeal", false)
		}
		switch kind {
		case KindMetaLeads:
			for _, k := range []string{"accessToken", "appSecret", "verifyToken"} {
				v := strings.TrimSpace(cfgStr(c, k))
				if v == "" || strings.HasPrefix(v, masked) {
					v = cfgStr(cur, k)
				}
				if len(v) > 600 {
					return nil, &FieldError{k, "Valor longo demais."}
				}
				if v != "" {
					base[k] = v
				}
			}
			if cfgStr(base, "verifyToken") == "" {
				base["verifyToken"] = "gapcore-" + randomString(10)
			}
		case KindSheet:
			raw := strings.TrimSpace(cfgStr(c, "url"))
			csvURL, err := sheetCSVURL(raw)
			if err != nil {
				return nil, err
			}
			pu, _ := url.Parse(csvURL)
			if err := s.sender.checkHost(ctx, pu.Hostname()); err != nil {
				return nil, &FieldError{"url", "Esse endereço não pode ser usado."}
			}
			base["url"] = raw
			iv, _ := c["intervalMin"].(float64)
			if iv < 5 {
				iv = 15
			}
			base["intervalMin"] = min(iv, 1440)
		}
		return base, nil
	case KindCalendar:
		owner := cfgStr(c, "ownerId")
		if owner == "" || !seesAll(u) {
			owner = u.ID
		}
		if !IsID(owner) {
			return nil, ErrInvalidRef
		}
		scope := cfgStr(c, "scope")
		if scope != "team" || !seesAll(u) {
			scope = "mine"
		}
		return map[string]any{"ownerId": owner, "scope": scope, "done": cfgBool(c, "done", false)}, nil
	case KindSite:
		site := strings.TrimSpace(cfgStr(c, "site"))
		if len(site) > 200 {
			return nil, &FieldError{"site", "Endereço longo demais."}
		}
		return map[string]any{"site": site}, nil
	}
	return nil, &FieldError{"kind", "Esse tipo de conexão ainda não está disponível."}
}

/* ── Recebimentos por link ──────────────────────────────────────────────── */

// receiveConnector handles POSTs to the link of the kinds of this file.
func (s *Service) receiveConnector(ctx context.Context, in Integration, contentType string, header http.Header, body []byte) (HookResult, error) {
	switch in.Kind {
	case KindMetaLeads:
		return s.receiveMetaLeads(ctx, in, header, body)
	case KindSite:
		return s.receiveVisit(ctx, in, body)
	case KindEmailIn:
		return s.receiveEmails(ctx, in, contentType, body)
	case KindNotesIn:
		return s.receiveNotes(ctx, in, contentType, body)
	}
	return HookResult{}, ErrNotFound
}

func (s *Service) logIn(ctx context.Context, in Integration, ok bool, summary string, detail map[string]any, sample map[string]string) {
	e := LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: ok, Summary: summary, Detail: detail, Sample: sample}
	if ok {
		e.Received = 1
	}
	if err := s.ints.LogIntegration(ctx, e); err != nil {
		s.log.WarnContext(ctx, "integration log failed", "err", err)
	}
}

/* Facebook e Instagram (Lead Ads) */

func (s *Service) receiveMetaLeads(ctx context.Context, in Integration, header http.Header, body []byte) (HookResult, error) {
	if secret := cfgStr(in.Config, "appSecret"); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(want), []byte(header.Get("X-Hub-Signature-256"))) {
			s.logIn(ctx, in, false, "Assinatura da Meta não confere — ignorado", nil, nil)
			return HookResult{}, ErrForbidden
		}
	}
	var p struct {
		Entry []struct {
			Changes []struct {
				Field string `json:"field"`
				Value struct {
					LeadgenID string `json:"leadgen_id"`
					FormID    string `json:"form_id"`
					AdName    string `json:"ad_name"`
					Platform  string `json:"platform"`
					FieldData []struct {
						Name   string   `json:"name"`
						Values []string `json:"values"`
					} `json:"field_data"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		s.logIn(ctx, in, false, "Não entendemos o que a Meta mandou", map[string]any{"body": truncate(string(body), 2000)}, nil)
		return HookResult{}, ErrBadPayload
	}
	res := HookResult{Results: []IntakeResult{}}
	opts := in.intakeOptions()
	if len(p.Entry) == 0 {
		// Zapier / Make send the lead's fields flat: same rules as "receber por link".
		records, err := ParsePayload("application/json", body)
		if err != nil || len(records) == 0 {
			return res, ErrBadPayload
		}
		for _, flat := range records[:min(len(records), 100)] {
			rec, _ := MapFields(flat, in.fieldMap())
			r, err := s.Intake(ctx, in.CompanyID, opts, rec)
			if err != nil {
				res.Errors = append(res.Errors, errText(err))
				s.logIn(ctx, in, false, errText(err), map[string]any{"fields": flat}, flat)
				continue
			}
			res.Received++
			res.Results = append(res.Results, r)
			s.logIn(ctx, in, true, intakeSummary(r), map[string]any{"fields": flat}, flat)
		}
		return res, nil
	}
	for _, e := range p.Entry {
		for _, ch := range e.Changes {
			if ch.Field != "leadgen" {
				continue
			}
			flat := map[string]string{}
			for _, f := range ch.Value.FieldData {
				flat[f.Name] = strings.Join(f.Values, ", ")
			}
			if len(flat) == 0 && ch.Value.LeadgenID != "" {
				got, err := s.fetchMetaLead(ctx, cfgStr(in.Config, "accessToken"), ch.Value.LeadgenID)
				if err != nil {
					msg := "Lead " + ch.Value.LeadgenID + ": " + err.Error()
					res.Errors = append(res.Errors, msg)
					s.logIn(ctx, in, false, msg, nil, nil)
					continue
				}
				flat = got
			}
			if len(flat) == 0 {
				continue
			}
			rec, _ := MapFields(flat, in.fieldMap())
			if rec.ExternalID == "" {
				rec.ExternalID = ch.Value.LeadgenID
			}
			if rec.Title == "" {
				rec.Title = firstNonEmpty(ch.Value.AdName, "Lead do "+map[bool]string{true: "Instagram", false: "Facebook"}[strings.EqualFold(ch.Value.Platform, "ig")])
			}
			r, err := s.Intake(ctx, in.CompanyID, opts, rec)
			if err != nil {
				res.Errors = append(res.Errors, errText(err))
				s.logIn(ctx, in, false, errText(err), map[string]any{"fields": flat}, flat)
				continue
			}
			res.Received++
			res.Results = append(res.Results, r)
			s.logIn(ctx, in, true, intakeSummary(r), map[string]any{"fields": flat}, flat)
		}
	}
	return res, nil
}

var graphBase = "https://graph.facebook.com/v21.0/"

func (s *Service) fetchMetaLead(ctx context.Context, token, id string) (map[string]string, error) {
	if token == "" {
		return nil, errors.New("falta o token de acesso da página (Configurar › Token)")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, graphBase+url.PathEscape(id)+"?fields=field_data,ad_name,platform&access_token="+url.QueryEscape(token), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.New("não conseguimos falar com a Meta")
	}
	defer resp.Body.Close()
	var out struct {
		FieldData []struct {
			Name   string   `json:"name"`
			Values []string `json:"values"`
		} `json:"field_data"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, errors.New("resposta inesperada da Meta")
	}
	if out.Error != nil {
		return nil, errors.New("Meta: " + truncate(out.Error.Message, 200))
	}
	flat := map[string]string{}
	for _, f := range out.FieldData {
		flat[f.Name] = strings.Join(f.Values, ", ")
	}
	return flat, nil
}

// VerifyMeta: Meta's GET check for meta_leads links (WhatsApp's is in whatsapp_svc.go).
func (s *Service) verifyMetaLeads(ctx context.Context, in Integration, verify, challenge string) (string, error) {
	if cfgStr(in.Config, "verifyToken") == "" || cfgStr(in.Config, "verifyToken") != verify {
		return "", ErrForbidden
	}
	// Not a lead: logged without counting as received.
	_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: true,
		Summary: "A Meta confirmou o link (webhook verificado)"})
	return challenge, nil
}

/* Anotações de outros apps */

func (s *Service) receiveNotes(ctx context.Context, in Integration, contentType string, body []byte) (HookResult, error) {
	records, err := ParsePayload(contentType, body)
	if err != nil || len(records) == 0 {
		s.logIn(ctx, in, false, "Não entendemos o que chegou (esperado JSON ou formulário)", map[string]any{"body": truncate(string(body), 2000)}, nil)
		return HookResult{}, ErrBadPayload
	}
	res := HookResult{Results: []IntakeResult{}}
	opts := in.intakeOptions()
	for _, flat := range records[:min(len(records), 100)] {
		rec, _ := MapFields(flat, in.fieldMap())
		// The page title is part of the note, not a negotiation's name.
		if rec.Title != "" {
			rec.Note = strings.TrimSpace(rec.Title + "\n" + rec.Note)
			rec.Title = ""
		}
		if strings.TrimSpace(rec.Note) == "" {
			msg := "Chegou sem texto de anotação"
			res.Errors = append(res.Errors, msg)
			s.logIn(ctx, in, false, msg, map[string]any{"fields": flat}, flat)
			continue
		}
		r, err := s.Intake(ctx, in.CompanyID, opts, rec)
		if err != nil {
			res.Errors = append(res.Errors, errText(err))
			s.logIn(ctx, in, false, errText(err), map[string]any{"fields": flat}, flat)
			continue
		}
		res.Received++
		res.Results = append(res.Results, r)
		s.logIn(ctx, in, true, "Anotação em "+r.ContactName+": "+truncate(rec.Note, 80), nil, flat)
	}
	return res, nil
}

/* E-mails no histórico */

var tagRe = regexp.MustCompile(`(?s)<style.*?</style>|<script.*?</script>|<[^>]+>`)
var spaceRe = regexp.MustCompile(`\n{3,}`)

func htmlToText(h string) string {
	h = regexp.MustCompile(`(?i)<br\s*/?>|</p>|</div>|</li>`).ReplaceAllString(h, "\n")
	t := html.UnescapeString(tagRe.ReplaceAllString(h, ""))
	return strings.TrimSpace(spaceRe.ReplaceAllString(t, "\n\n"))
}

var addrRe = regexp.MustCompile(`([^<>"\s,;]+@[^<>"\s,;]+\.[^<>"\s,;]+)`)

// addr: `"Maria" <maria@x.com>` → ("maria@x.com", "Maria").
func addr(v string) (string, string) {
	m := addrRe.FindString(v)
	name := strings.TrimSpace(strings.Trim(strings.Split(v, "<")[0], `" `))
	if name == m {
		name = ""
	}
	return strings.ToLower(m), name
}

func (s *Service) receiveEmails(ctx context.Context, in Integration, contentType string, body []byte) (HookResult, error) {
	records, err := ParsePayload(contentType, body)
	if err != nil || len(records) == 0 {
		s.logIn(ctx, in, false, "Não entendemos o que chegou (esperado JSON ou formulário)", map[string]any{"body": truncate(string(body), 2000)}, nil)
		return HookResult{}, ErrBadPayload
	}
	pg, err := s.pgStore()
	if err != nil {
		return HookResult{}, err
	}
	emails, err := pg.UserEmails(ctx, in.CompanyID)
	if err != nil {
		return HookResult{}, err
	}

	res := HookResult{Results: []IntakeResult{}}
	for _, flat := range records[:min(len(records), 50)] {
		get := func(keys ...string) string {
			for k, v := range flat {
				nk := NormalizeKey(k)
				for _, want := range keys {
					if nk == want && strings.TrimSpace(v) != "" {
						return v
					}
				}
			}
			return ""
		}
		from, fromName := addr(get("from", "de", "remetente", "sender", "fromemail", "fromaddress"))
		to, toName := addr(get("to", "para", "destinatario", "recipient", "toemail", "toaddress"))
		subject := collapse(get("subject", "assunto", "titulo"))
		text := get("text", "body", "bodyplain", "plain", "texto", "corpo", "mensagem", "message", "snippet", "content")
		if text == "" {
			text = htmlToText(get("html", "bodyhtml", "htmlbody"))
		}
		dir := strings.ToLower(get("direction", "direcao"))
		if dir != "in" && dir != "out" {
			dir = "in"
			if emails[from] {
				dir = "out"
			}
		}
		client, clientName := from, fromName
		if dir == "out" {
			client, clientName = to, toName
		}
		if client == "" {
			msg := "E-mail sem endereço do cliente (campos from/to)"
			res.Errors = append(res.Errors, msg)
			s.logIn(ctx, in, false, msg, map[string]any{"fields": flat}, flat)
			continue
		}
		if utf8.RuneCountInString(text) > 20000 {
			text = string([]rune(text)[:20000])
		}
		opts := in.intakeOptions()
		opts.CreateDeal = opts.CreateDeal && dir == "in"
		r, err := s.Intake(ctx, in.CompanyID, opts, Record{Email: client, Name: clientName, Title: subject})
		if err != nil {
			res.Errors = append(res.Errors, errText(err))
			s.logIn(ctx, in, false, errText(err), map[string]any{"fields": flat}, flat)
			continue
		}
		ext := truncate(get("messageid", "id", "msgid"), 200)
		inserted, err := pg.InsertEmailIn(ctx, in, r.ContactID, dir, client, truncate(subject, 300), firstNonEmpty(text, "(sem texto)"), ext)
		if err != nil {
			return res, err
		}
		if !inserted {
			continue
		}
		res.Received++
		res.Results = append(res.Results, r)
		label := "E-mail de " + r.ContactName
		if dir == "out" {
			label = "E-mail para " + r.ContactName
		}
		s.logIn(ctx, in, true, label+": "+truncate(subject, 80), nil, flat)
	}
	return res, nil
}

func (s *PgStore) UserEmails(ctx context.Context, companyID string) (map[string]bool, error) {
	rows, err := s.db.Query(ctx, `SELECT lower(email::text) FROM users WHERE company_id = $1`, companyID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, e := range list {
		out[e] = true
	}
	return out, err
}

func (s *PgStore) InsertEmailIn(ctx context.Context, in Integration, contactID, dir, email, subject, body, externalID string) (bool, error) {
	inserted := false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		status := "received"
		if dir == "out" {
			status = "sent"
		}
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO crm_messages (company_id, integration_id, contact_id, channel, direction, external_id, email, subject, body, status)
			VALUES ($1, $2, $3, 'email', $4, nullif($5, ''), $6, nullif($7, ''), $8, $9)
			ON CONFLICT (integration_id, external_id) WHERE external_id IS NOT NULL DO NOTHING RETURNING id::text`,
			in.CompanyID, in.ID, contactID, dir, externalID, email, subject, body, status).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		inserted = true
		var name string
		_ = tx.QueryRow(ctx, `SELECT name FROM crm_contacts WHERE id = $1`, contactID).Scan(&name)
		typ := "message.received"
		if dir == "out" {
			typ = "message.sent"
		}
		return emit(ctx, tx, in.CompanyID, Actor{Name: in.Name, Integration: "int:" + in.ID}, "contact", contactID, typ,
			map[string]any{"target": name, "messageId": id, "preview": truncate(firstNonEmpty(subject, body), 140), "channel": "email"})
	})
	return inserted, err
}

/* Métricas do site */

type visitIn struct {
	V  string `json:"v"`
	P  string `json:"p"`
	R  string `json:"r"`
	US string `json:"us"`
	UM string `json:"um"`
	UC string `json:"uc"`
}

func (s *Service) receiveVisit(ctx context.Context, in Integration, body []byte) (HookResult, error) {
	var v visitIn
	if err := json.Unmarshal(body, &v); err != nil || v.V == "" {
		return HookResult{}, ErrBadPayload
	}
	clip := func(x string, n int) string {
		x = strings.TrimSpace(x)
		if utf8.RuneCountInString(x) > n {
			return string([]rune(x)[:n])
		}
		return x
	}
	pg, err := s.pgStore()
	if err != nil {
		return HookResult{}, err
	}
	// Referrers from the site itself are not a source.
	ref := clip(v.R, 500)
	if site := cfgStr(in.Config, "site"); site != "" && ref != "" {
		if ru, err := url.Parse(ref); err == nil && strings.Contains(strings.ToLower(site), strings.TrimPrefix(strings.ToLower(ru.Hostname()), "www.")) {
			ref = ""
		}
	}
	if err := pg.InsertVisit(ctx, in.CompanyID, in.ID, clip(v.V, 64), firstNonEmpty(clip(v.P, 500), "/"), ref, clip(v.US, 120), clip(v.UM, 120), clip(v.UC, 120)); err != nil {
		return HookResult{}, err
	}
	return HookResult{Received: 1, Results: []IntakeResult{}}, nil
}

func (s *PgStore) InsertVisit(ctx context.Context, companyID, integrationID, visitor, path, ref, us, um, uc string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO crm_site_visits (company_id, integration_id, visitor_id, path, referrer, utm_source, utm_medium, utm_campaign, contact_id)
		VALUES ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), nullif($7, ''), nullif($8, ''),
		        (SELECT contact_id FROM crm_site_visits WHERE company_id = $1 AND visitor_id = $3 AND contact_id IS NOT NULL LIMIT 1))`,
		companyID, integrationID, visitor, path, ref, us, um, uc)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE crm_integrations SET received = received + 1, last_event_at = now() WHERE id = $1`, integrationID)
	return err
}

// LinkVisitor ties a visitor's visits to the contact a form created.
func (s *PgStore) LinkVisitor(ctx context.Context, companyID, visitor, contactID string) error {
	_, err := s.db.Exec(ctx, `UPDATE crm_site_visits SET contact_id = $3 WHERE company_id = $1 AND visitor_id = $2 AND contact_id IS NULL`, companyID, visitor, contactID)
	return err
}

type SiteStats struct {
	Visits   int         `json:"visits"`
	Visitors int         `json:"visitors"`
	Leads    int         `json:"leads"`
	Days     []SiteDay   `json:"days"`
	Pages    []SiteCount `json:"pages"`
	Sources  []SiteCount `json:"sources"`
}
type SiteDay struct {
	Date     string `json:"date"`
	Visits   int    `json:"visits"`
	Visitors int    `json:"visitors"`
}
type SiteCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func (s *PgStore) SiteStats(ctx context.Context, companyID, integrationID string, days int) (SiteStats, error) {
	st := SiteStats{Days: []SiteDay{}, Pages: []SiteCount{}, Sources: []SiteCount{}}
	from := time.Now().AddDate(0, 0, -days)
	if err := s.db.QueryRow(ctx, `SELECT count(*), count(DISTINCT visitor_id), count(DISTINCT contact_id)
		FROM crm_site_visits WHERE company_id = $1 AND integration_id = $3 AND created_at >= $2`, companyID, from, integrationID).Scan(&st.Visits, &st.Visitors, &st.Leads); err != nil {
		return st, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT to_char(d, 'YYYY-MM-DD'),
		       (SELECT count(*) FROM crm_site_visits v WHERE v.company_id = $1 AND v.integration_id = $3 AND (v.created_at AT TIME ZONE 'America/Sao_Paulo')::date = d),
		       (SELECT count(DISTINCT visitor_id) FROM crm_site_visits v WHERE v.company_id = $1 AND v.integration_id = $3 AND (v.created_at AT TIME ZONE 'America/Sao_Paulo')::date = d)
		FROM generate_series(($2::timestamptz AT TIME ZONE 'America/Sao_Paulo')::date + 1, (now() AT TIME ZONE 'America/Sao_Paulo')::date, interval '1 day') d`, companyID, from, integrationID)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var d SiteDay
		if err := rows.Scan(&d.Date, &d.Visits, &d.Visitors); err != nil {
			rows.Close()
			return st, err
		}
		st.Days = append(st.Days, d)
	}
	rows.Close()
	count := func(sql string) ([]SiteCount, error) {
		rows, err := s.db.Query(ctx, sql, companyID, from, integrationID)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SiteCount, error) {
			var c SiteCount
			return c, r.Scan(&c.Name, &c.Count)
		})
	}
	if st.Pages, err = count(`SELECT path, count(*) FROM crm_site_visits WHERE company_id = $1 AND integration_id = $3 AND created_at >= $2 GROUP BY 1 ORDER BY 2 DESC LIMIT 10`); err != nil {
		return st, err
	}
	st.Sources, err = count(`SELECT coalesce(utm_source, substring(referrer FROM '^[a-z]+://(?:www\.)?([^/:]+)'), 'Acesso direto'), count(DISTINCT visitor_id)
		FROM crm_site_visits WHERE company_id = $1 AND integration_id = $3 AND created_at >= $2 GROUP BY 1 ORDER BY 2 DESC LIMIT 10`)
	return st, err
}

func (s *Service) SiteStats(ctx context.Context, u auth.User, id string) (SiteStats, error) {
	if err := s.canManage(u); err != nil {
		return SiteStats{}, err
	}
	in, err := s.ints.Integration(ctx, u.CompanyID, id)
	if err != nil {
		return SiteStats{}, err
	}
	if in.Kind != KindSite {
		return SiteStats{}, ErrNotFound
	}
	pg, err := s.pgStore()
	if err != nil {
		return SiteStats{}, err
	}
	return pg.SiteStats(ctx, u.CompanyID, in.ID, 30)
}

/* ── Agenda (ICS) ───────────────────────────────────────────────────────── */

// CalendarFeed is the .ics of the tasks of the link's owner (or the team).
func (s *Service) CalendarFeed(ctx context.Context, token string) (string, error) {
	if s.ints == nil || len(token) < 20 || len(token) > 100 {
		return "", ErrNotFound
	}
	sum := sha256.Sum256([]byte(token))
	in, err := s.ints.IntegrationByToken(ctx, sum[:])
	if err != nil {
		return "", err
	}
	if in.Kind != KindCalendar || in.Status != "active" {
		return "", ErrNotFound
	}
	pg, err := s.pgStore()
	if err != nil {
		return "", err
	}
	owner := cfgStr(in.Config, "ownerId")
	if cfgStr(in.Config, "scope") == "team" {
		owner = ""
	}
	tasks, err := pg.Tasks(ctx, in.CompanyID, TaskFilter{OwnerID: owner, When: "all", Limit: 2000})
	if err != nil {
		return "", err
	}
	_, _ = pg.db.Exec(ctx, `UPDATE crm_integrations SET last_event_at = now(), sent = sent + 1 WHERE id = $1`, in.ID)
	return buildICS(in.Name, tasks, cfgBool(in.Config, "done", false), time.Now()), nil
}

func icsEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`).Replace(s)
}

// icsFold breaks lines at 75 octets, as RFC 5545 asks.
func icsFold(line string) string {
	if len(line) <= 75 {
		return line + "\r\n"
	}
	var b strings.Builder
	n := 0
	for _, r := range line {
		rl := utf8.RuneLen(r)
		if n+rl > 75 {
			b.WriteString("\r\n ")
			n = 1
		}
		b.WriteRune(r)
		n += rl
	}
	b.WriteString("\r\n")
	return b.String()
}

func buildICS(name string, tasks []Task, includeDone bool, now time.Time) string {
	var b strings.Builder
	w := func(l string) { b.WriteString(icsFold(l)) }
	w("BEGIN:VCALENDAR")
	w("VERSION:2.0")
	w("PRODID:-//GapCore//CRM//PT-BR")
	w("CALSCALE:GREGORIAN")
	w("METHOD:PUBLISH")
	w("X-WR-CALNAME:" + icsEscape(name))
	w("X-WR-TIMEZONE:America/Sao_Paulo")
	w("REFRESH-INTERVAL;VALUE=DURATION:PT15M")
	w("X-PUBLISHED-TTL:PT15M")
	stamp := now.UTC().Format("20060102T150405Z")
	cutoff := now.AddDate(0, 0, -60)
	for _, t := range tasks {
		if t.DoneAt != nil && !includeDone {
			continue
		}
		if t.DueAt.Before(cutoff) {
			continue
		}
		dur := 30
		if t.DurationMin != nil && *t.DurationMin > 0 {
			dur = *t.DurationMin
		}
		title := taskKinds[t.Kind] + ": " + t.Title
		who := ""
		switch {
		case t.Contact != nil:
			who = t.Contact.Name
		case t.Organization != nil:
			who = t.Organization.Name
		}
		if who != "" && !strings.Contains(t.Title, who) {
			title += " — " + who
		}
		if t.DoneAt != nil {
			title = "✓ " + title
		}
		desc := []string{}
		if t.Deal != nil {
			desc = append(desc, "Negociação: "+t.Deal.Name)
		}
		if t.Contact != nil && t.Contact.Phone != "" {
			desc = append(desc, "Telefone: "+t.Contact.Phone)
		}
		if t.Notes != "" {
			desc = append(desc, t.Notes)
		}
		w("BEGIN:VEVENT")
		w("UID:task-" + t.ID + "@gapcore")
		w("DTSTAMP:" + stamp)
		w("DTSTART:" + t.DueAt.UTC().Format("20060102T150405Z"))
		w("DTEND:" + t.DueAt.Add(time.Duration(dur)*time.Minute).UTC().Format("20060102T150405Z"))
		w("SUMMARY:" + icsEscape(title))
		if len(desc) > 0 {
			w("DESCRIPTION:" + icsEscape(strings.Join(desc, "\n")))
		}
		if t.DoneAt == nil {
			w("BEGIN:VALARM")
			w("TRIGGER:-PT10M")
			w("ACTION:DISPLAY")
			w("DESCRIPTION:" + icsEscape(title))
			w("END:VALARM")
		}
		w("END:VEVENT")
	}
	w("END:VCALENDAR")
	return b.String()
}

/* ── Planilha sincronizada ──────────────────────────────────────────────── */

var sheetIDRe = regexp.MustCompile(`docs\.google\.com/spreadsheets/d/([a-zA-Z0-9_-]+)`)
var gidRe = regexp.MustCompile(`[#&?]gid=([0-9]+)`)

// sheetCSVURL turns a Google Sheets link into its CSV export; other https
// links (a published CSV) are used as they are.
func sheetCSVURL(raw string) (string, error) {
	if raw == "" {
		return "", &FieldError{"url", "Cole o link da planilha."}
	}
	if m := sheetIDRe.FindStringSubmatch(raw); m != nil {
		if strings.Contains(raw, "/pub?") || strings.Contains(raw, "output=csv") {
			return raw, nil
		}
		u := "https://docs.google.com/spreadsheets/d/" + m[1] + "/export?format=csv"
		if g := gidRe.FindStringSubmatch(raw); g != nil {
			u += "&gid=" + g[1]
		}
		return u, nil
	}
	pu, err := url.Parse(raw)
	if err != nil || (pu.Scheme != "https" && pu.Scheme != "http") || pu.Host == "" {
		return "", &FieldError{"url", "Confira o link: ele deve começar com https://"}
	}
	return raw, nil
}

func (s *Service) fetchCSV(ctx context.Context, raw string) ([]map[string]string, error) {
	u, err := sheetCSVURL(raw)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: s.sender.client.Transport,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > 5 {
				return errors.New("muitos redirecionamentos")
			}
			return nil
		}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("User-Agent", "GapCore-Sheets/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("não conseguimos abrir a planilha")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, errors.New("a planilha não está acessível — compartilhe como “Qualquer pessoa com o link pode ver”")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if err != nil {
		return nil, err
	}
	text := strings.TrimPrefix(string(data), string([]byte{0xEF, 0xBB, 0xBF}))
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") || strings.HasPrefix(strings.TrimSpace(strings.ToLower(text)), "<!doctype") {
		return nil, errors.New("a planilha não está acessível — compartilhe como “Qualquer pessoa com o link pode ver”")
	}
	return parseCSV(text)
}

func parseCSV(text string) ([]map[string]string, error) {
	first, _, _ := strings.Cut(text, "\n")
	r := csv.NewReader(strings.NewReader(text))
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	if strings.Count(first, ";") > strings.Count(first, ",") {
		r.Comma = ';'
	} else if strings.Count(first, "\t") > strings.Count(first, ",") {
		r.Comma = '\t'
	}
	all, err := r.ReadAll()
	if err != nil {
		return nil, errors.New("não conseguimos ler a planilha")
	}
	if len(all) < 2 {
		return nil, nil
	}
	head := all[0]
	out := []map[string]string{}
	for _, row := range all[1:] {
		m := map[string]string{}
		for i, v := range row {
			if i < len(head) && strings.TrimSpace(head[i]) != "" && strings.TrimSpace(v) != "" {
				m[strings.TrimSpace(head[i])] = strings.TrimSpace(v)
			}
		}
		if len(m) > 0 {
			out = append(out, m)
		}
	}
	return out, nil
}

func shortHash(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// rowSeen: has this exact row (hash) or this client (key) come from the sheet before?
func (s *PgStore) sheetSeen(ctx context.Context, companyID, provider, id string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_external_refs WHERE company_id = $1 AND provider = $2 AND entity_type = 'contact' AND external_id = $3)`,
		companyID, provider, id).Scan(&ok)
	return ok, err
}

func (s *PgStore) sheetMark(ctx context.Context, companyID, provider, contactID string, ids ...string) error {
	for _, id := range ids {
		if _, err := s.db.Exec(ctx, `INSERT INTO crm_external_refs (company_id, provider, entity_type, external_id, entity_id)
			VALUES ($1, $2, 'contact', $3, $4) ON CONFLICT DO NOTHING`, companyID, provider, id, contactID); err != nil {
			return err
		}
	}
	return nil
}

type SyncResult struct {
	Rows    int `json:"rows"`
	New     int `json:"new"`
	Updated int `json:"updated"`
	Skipped int `json:"skipped"`
	Errors  int `json:"errors"`
}

// syncSheet reads the sheet and brings in only the rows that are new or changed.
func (s *Service) syncSheet(ctx context.Context, in Integration) (SyncResult, error) {
	var res SyncResult
	pg, err := s.pgStore()
	if err != nil {
		return res, err
	}
	defer func() {
		next := time.Now().Add(time.Duration(max(cfgNum(in.Config, "intervalMin"), 5)) * time.Minute)
		_, _ = pg.db.Exec(ctx, `UPDATE crm_integrations SET next_attempt_at = $2, last_error = $3 WHERE id = $1`, in.ID, next,
			map[bool]any{true: nil, false: errString(err)}[err == nil])
	}()
	rows, err := s.fetchCSV(ctx, cfgStr(in.Config, "url"))
	if err != nil {
		s.logIn(ctx, in, false, "Sincronização falhou: "+err.Error(), nil, nil)
		return res, err
	}
	if len(rows) > 5000 {
		rows = rows[:5000]
	}
	res.Rows = len(rows)
	provider := "sheet:" + in.ID
	opts := in.intakeOptions()
	custom := in.fieldMap()
	var sample map[string]string
	for _, flat := range rows {
		if sample == nil {
			sample = flat
		}
		rec, _ := MapFields(flat, custom)
		raw, _ := json.Marshal(flat)
		hash := "h:" + shortHash(string(raw))
		if seen, err := pg.sheetSeen(ctx, in.CompanyID, provider, hash); err != nil {
			return res, err
		} else if seen {
			res.Skipped++
			continue
		}
		key := strings.ToLower(firstNonEmpty(rec.ExternalID, rec.Email, Digits(rec.Phone), rec.Name, rec.Company))
		keyID := "k:" + shortHash(key)
		known, err := pg.sheetSeen(ctx, in.CompanyID, provider, keyID)
		if err != nil {
			return res, err
		}
		o := opts
		o.CreateDeal = opts.CreateDeal && !known
		r, err := s.Intake(ctx, in.CompanyID, o, rec)
		if err != nil {
			res.Errors++
			continue
		}
		if r.ContactID != "" {
			if err := pg.sheetMark(ctx, in.CompanyID, provider, r.ContactID, hash, keyID); err != nil {
				return res, err
			}
		}
		if known {
			res.Updated++
		} else {
			res.New++
		}
	}
	summary := fmt.Sprintf("Planilha sincronizada: %d %s — %d novas, %d atualizadas, %d sem mudança", res.Rows, plural(res.Rows, "linha", "linhas"), res.New, res.Updated, res.Skipped)
	if res.Errors > 0 {
		summary += fmt.Sprintf(", %d com erro", res.Errors)
	}
	_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "in", OK: res.Errors < max(res.Rows, 1),
		Received: res.New + res.Updated, Summary: summary, Sample: sample})
	return res, nil
}

func cfgNum(c map[string]any, k string) int {
	if v, ok := c[k].(float64); ok {
		return int(v)
	}
	return 0
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return truncate(err.Error(), 300)
}

// SyncSheetNow is the "Sincronizar agora" button.
func (s *Service) SyncSheetNow(ctx context.Context, u auth.User, id string) (SyncResult, error) {
	if err := s.canManage(u); err != nil {
		return SyncResult{}, err
	}
	in, err := s.ints.Integration(ctx, u.CompanyID, id)
	if err != nil {
		return SyncResult{}, err
	}
	if in.Kind != KindSheet {
		return SyncResult{}, ErrNotFound
	}
	res, err := s.syncSheet(ctx, in)
	if err != nil {
		var fe *FieldError
		if errors.As(err, &fe) {
			return res, err
		}
		return res, &FieldError{"url", err.Error()}
	}
	return res, nil
}

func (s *PgStore) DueSheets(ctx context.Context) ([]Integration, error) {
	rows, err := s.db.Query(ctx, `SELECT `+integrationCols+` FROM crm_integrations
		WHERE kind = 'gsheet' AND status = 'active' AND (next_attempt_at IS NULL OR next_attempt_at <= now()) LIMIT 20`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Integration, error) { return s.scanIntegration(r) })
}

// RunSheetSync keeps synced spreadsheets up to date.
func (s *Service) RunSheetSync(ctx context.Context) {
	if s.pg == nil || s.ints == nil {
		return
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		list, err := s.pg.DueSheets(ctx)
		if err != nil {
			s.log.Warn("sheet sync: list failed", "err", err)
			continue
		}
		for _, in := range list {
			c, cancel := context.WithTimeout(ctx, 2*time.Minute)
			if _, err := s.syncSheet(c, in); err != nil {
				s.log.Info("sheet sync failed", "integration", in.ID, "err", err)
			}
			cancel()
		}
	}
}
