package crm

// Google Agenda de cada pessoa: a tarefa agendada no CRM vira um evento na
// agenda do responsável — mesmo título, horário, duração e detalhes —, com
// link do Google Meet e convite por e-mail para o cliente quando a pessoa
// escolhe. Editar, remarcar ou excluir a tarefa faz o mesmo com o evento.
//
// The browser gets a one-time code from Google's popup (same OAuth client as
// "Entrar com Google"); the API exchanges it for a refresh token that never
// leaves the server.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

// GoogleCalendarScope: create and change events only — no reading the rest of the agenda.
const GoogleCalendarScope = "openid email https://www.googleapis.com/auth/calendar.events"

var (
	ErrGoogleOff         = errors.New("google is not configured")
	ErrGoogleRejected    = errors.New("google rejected the authorization")
	ErrGoogleNoScope     = errors.New("calendar permission not granted")
	ErrGoogleNoRefresh   = errors.New("google sent no refresh token")
	ErrGoogleNotLinked   = errors.New("no google account linked")
	ErrGoogleExpired     = errors.New("google access was revoked")
	errGoogleEventGone   = errors.New("event no longer exists")
	googleTimeZone       = "America/Sao_Paulo"
	googleDefaultMinutes = 30
)

type googleAPI struct {
	clientID, secret string
	tokenURL         string
	revokeURL        string
	apiBase          string
	http             *http.Client
}

// WithGoogle turns on Google Agenda (empty credentials: off).
func (s *Service) WithGoogle(clientID, secret string) *Service {
	if clientID != "" && secret != "" {
		s.google = &googleAPI{
			clientID:  clientID,
			secret:    secret,
			tokenURL:  "https://oauth2.googleapis.com/token",
			revokeURL: "https://oauth2.googleapis.com/revoke",
			apiBase:   "https://www.googleapis.com/calendar/v3",
			http:      &http.Client{Timeout: 15 * time.Second},
		}
	}
	return s
}

// GoogleStatus: what the screens need to offer "Conectar Google Agenda".
type GoogleStatus struct {
	Available bool   `json:"available"`
	Connected bool   `json:"connected"`
	Email     string `json:"email,omitempty"`
	ClientID  string `json:"clientId,omitempty"`
	Scope     string `json:"scope,omitempty"`
}

// TaskEvent: the Google Agenda event of a task.
type TaskEvent struct {
	UserID    string   `json:"userId"`
	URL       string   `json:"url,omitempty"`
	MeetURL   string   `json:"meetUrl,omitempty"`
	Attendees []string `json:"attendees"`
}

/* ── Store ──────────────────────────────────────────────────────────────── */

type googleAccount struct {
	UserID, CompanyID, Email, Refresh, Access, CalendarID string
	Expires                                               *time.Time
}

func (s *PgStore) googleAccount(ctx context.Context, companyID, userID string) (googleAccount, error) {
	a := googleAccount{UserID: userID, CompanyID: companyID}
	var access *string
	err := s.db.QueryRow(ctx, `SELECT email::text, refresh_token, access_token, access_expires_at, calendar_id
		FROM crm_google_accounts WHERE company_id = $1 AND user_id = $2`, companyID, userID).
		Scan(&a.Email, &a.Refresh, &access, &a.Expires, &a.CalendarID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrGoogleNotLinked
	}
	if err != nil {
		return a, err
	}
	if a.Refresh, err = s.box.Open(a.Refresh); err != nil {
		return a, err
	}
	a.Access, err = s.box.Open(str(access))
	return a, err
}

func (s *PgStore) saveGoogleAccount(ctx context.Context, a googleAccount) error {
	a.Refresh, a.Access = s.box.Seal(a.Refresh), s.box.Seal(a.Access)
	_, err := s.db.Exec(ctx, `INSERT INTO crm_google_accounts (user_id, company_id, email, refresh_token, access_token, access_expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (user_id) DO UPDATE SET company_id = $2, email = $3, refresh_token = $4, access_token = $5,
			access_expires_at = $6, updated_at = now()`, a.UserID, a.CompanyID, a.Email, a.Refresh, nz(&a.Access), a.Expires)
	return err
}

func (s *PgStore) saveGoogleAccess(ctx context.Context, userID, token string, exp time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE crm_google_accounts SET access_token = $2, access_expires_at = $3, updated_at = now()
		WHERE user_id = $1`, userID, s.box.Seal(token), exp)
	return err
}

func (s *PgStore) deleteGoogleAccount(ctx context.Context, companyID, userID string) (string, error) {
	var refresh string
	err := s.db.QueryRow(ctx, `DELETE FROM crm_google_accounts WHERE company_id = $1 AND user_id = $2 RETURNING refresh_token`,
		companyID, userID).Scan(&refresh)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Undecryptable: nothing to revoke at Google, the row is gone anyway.
	refresh, _ = s.box.Open(refresh)
	return refresh, nil
}

func (s *PgStore) googleUsers(ctx context.Context, companyID string) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT user_id::text FROM crm_google_accounts WHERE company_id = $1`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// setTaskEvent records (or, with an empty id, forgets) a task's event.
// keepLink keeps who and with whom, so restoring the task can recreate it.
func (s *PgStore) setTaskEvent(ctx context.Context, companyID, taskID, userID, eventID, eventURL, meetURL string, attendees []string) error {
	if attendees == nil {
		attendees = []string{}
	}
	_, err := s.db.Exec(ctx, `UPDATE crm_tasks SET google_user_id = $3, google_event_id = $4, google_event_url = $5,
		meet_url = $6, attendees = $7 WHERE company_id = $1 AND id = $2`,
		companyID, taskID, nz(&userID), nz(&eventID), nz(&eventURL), nz(&meetURL), attendees)
	return err
}

/* ── Google HTTP ────────────────────────────────────────────────────────── */

type googleTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	IDToken      string `json:"id_token"`
	Error        string `json:"error"`
}

func (g *googleAPI) token(ctx context.Context, form url.Values) (googleTokens, error) {
	form.Set("client_id", g.clientID)
	form.Set("client_secret", g.secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return googleTokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := g.http.Do(req)
	if err != nil {
		return googleTokens{}, fmt.Errorf("google token endpoint: %w", err)
	}
	defer res.Body.Close()
	var t googleTokens
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&t)
	if res.StatusCode != http.StatusOK || t.AccessToken == "" {
		if t.Error == "invalid_grant" && form.Get("grant_type") == "refresh_token" {
			return t, ErrGoogleExpired
		}
		return t, ErrGoogleRejected
	}
	return t, nil
}

// idTokenEmail reads the e-mail of an ID token received directly from Google's
// token endpoint over TLS (OpenID Connect Core §3.1.3.7), checking audience.
func idTokenEmail(idToken, clientID string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var c struct {
		Aud   string `json:"aud"`
		Email string `json:"email"`
	}
	if json.Unmarshal(payload, &c) != nil || c.Aud != clientID {
		return ""
	}
	return strings.ToLower(c.Email)
}

type googleError struct {
	Status  int
	Message string
}

func (e *googleError) Error() string {
	return fmt.Sprintf("google calendar %d: %s", e.Status, e.Message)
}

// call does one Calendar API request; out may be nil.
func (g *googleAPI) call(ctx context.Context, token, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.apiBase+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("google calendar: %w", err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		return errGoogleEventGone
	case res.StatusCode >= 300:
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return &googleError{res.StatusCode, e.Error.Message}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

/* ── Conectar / desconectar ─────────────────────────────────────────────── */

func (s *Service) GoogleStatus(ctx context.Context, u auth.User) (GoogleStatus, error) {
	st := GoogleStatus{}
	if s.google == nil || s.pg == nil {
		return st, nil
	}
	st.Available, st.ClientID, st.Scope = true, s.google.clientID, GoogleCalendarScope
	a, err := s.pg.googleAccount(ctx, u.CompanyID, u.ID)
	switch {
	case errors.Is(err, ErrGoogleNotLinked):
		return st, nil
	case err != nil:
		return st, err
	}
	st.Connected, st.Email = true, a.Email
	return st, nil
}

// ConnectGoogle exchanges the popup's code and keeps the person's refresh token.
func (s *Service) ConnectGoogle(ctx context.Context, u auth.User, code string) (GoogleStatus, error) {
	if s.google == nil || s.pg == nil {
		return GoogleStatus{}, ErrGoogleOff
	}
	if code == "" || len(code) > 2048 {
		return GoogleStatus{}, ErrGoogleRejected
	}
	t, err := s.google.token(ctx, url.Values{"code": {code}, "grant_type": {"authorization_code"}, "redirect_uri": {"postmessage"}})
	if err != nil {
		return GoogleStatus{}, err
	}
	if !strings.Contains(" "+t.Scope+" ", " https://www.googleapis.com/auth/calendar.events ") {
		return GoogleStatus{}, ErrGoogleNoScope
	}
	a := googleAccount{UserID: u.ID, CompanyID: u.CompanyID, Email: idTokenEmail(t.IDToken, s.google.clientID), Refresh: t.RefreshToken, Access: t.AccessToken}
	if a.Email == "" {
		a.Email = u.Email
	}
	if a.Refresh == "" {
		// Google only hands a refresh token on the first consent; reconnecting
		// keeps the one we already have.
		old, err := s.pg.googleAccount(ctx, u.CompanyID, u.ID)
		if err != nil {
			return GoogleStatus{}, ErrGoogleNoRefresh
		}
		a.Refresh = old.Refresh
	}
	exp := time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	a.Expires = &exp
	if err := s.pg.saveGoogleAccount(ctx, a); err != nil {
		return GoogleStatus{}, err
	}
	return s.GoogleStatus(ctx, u)
}

func (s *Service) DisconnectGoogle(ctx context.Context, u auth.User) error {
	if s.pg == nil {
		return ErrNoDatabase
	}
	refresh, err := s.pg.deleteGoogleAccount(ctx, u.CompanyID, u.ID)
	if err != nil || refresh == "" || s.google == nil {
		return err
	}
	// Best effort: also revoke the grant on Google's side.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.google.revokeURL, strings.NewReader(url.Values{"token": {refresh}}.Encode()))
	if err == nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if res, err := s.google.http.Do(req); err == nil {
			res.Body.Close()
		}
	}
	return nil
}

// googleAccess: a valid access token for the user, refreshing when needed.
func (s *Service) googleAccess(ctx context.Context, companyID, userID string) (googleAccount, string, error) {
	a, err := s.pg.googleAccount(ctx, companyID, userID)
	if err != nil {
		return a, "", err
	}
	if a.Access != "" && a.Expires != nil && time.Until(*a.Expires) > time.Minute {
		return a, a.Access, nil
	}
	t, err := s.google.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {a.Refresh}})
	if errors.Is(err, ErrGoogleExpired) {
		_, _ = s.pg.deleteGoogleAccount(ctx, companyID, userID)
		return a, "", err
	}
	if err != nil {
		return a, "", err
	}
	exp := time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	if err := s.pg.saveGoogleAccess(ctx, userID, t.AccessToken, exp); err != nil {
		s.log.Warn("google: save access token", "err", err)
	}
	return a, t.AccessToken, nil
}

/* ── Evento da tarefa ───────────────────────────────────────────────────── */

type gEventOut struct {
	ID          string `json:"id"`
	HTMLLink    string `json:"htmlLink"`
	HangoutLink string `json:"hangoutLink"`
}

// eventBody: the event as the task describes it.
func (s *Service) eventBody(t Task, attendees []string, meet, addMeet bool) map[string]any {
	minutes := googleDefaultMinutes
	if t.DurationMin != nil && *t.DurationMin > 0 {
		minutes = *t.DurationMin
	}
	var desc []string
	if t.Notes != "" {
		desc = append(desc, t.Notes)
	}
	var about []string
	about = append(about, taskKinds[t.Kind])
	if t.Deal != nil {
		about = append(about, "Negociação: "+t.Deal.Name)
	}
	if t.Contact != nil {
		c := "Cliente: " + t.Contact.Name
		if t.Contact.Phone != "" {
			c += " · " + t.Contact.Phone
		}
		about = append(about, c)
	}
	if t.Organization != nil {
		about = append(about, "Empresa: "+t.Organization.Name)
	}
	desc = append(desc, strings.Join(about, "\n"))
	if s.intCfg.AppURL != "" {
		desc = append(desc, "Abrir no GapCore CRM: "+strings.TrimRight(s.intCfg.AppURL, "/")+"/#/crm/tasks")
	}
	start := t.DueAt.In(brt)
	body := map[string]any{
		"summary":     t.Title,
		"description": strings.Join(desc, "\n\n"),
		"start":       map[string]string{"dateTime": start.Format(time.RFC3339), "timeZone": googleTimeZone},
		"end":         map[string]string{"dateTime": start.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339), "timeZone": googleTimeZone},
		"attendees":   attendeeList(attendees, t),
		"reminders":   map[string]any{"useDefault": true},
	}
	if s.intCfg.AppURL != "" {
		body["source"] = map[string]string{"title": "GapCore CRM", "url": strings.TrimRight(s.intCfg.AppURL, "/") + "/#/crm/tasks"}
	}
	switch {
	case addMeet:
		body["conferenceData"] = map[string]any{"createRequest": map[string]any{
			"requestId": t.ID + "-" + fmt.Sprint(time.Now().UnixNano()), "conferenceSolutionKey": map[string]string{"type": "hangoutsMeet"},
		}}
	case !meet:
		body["conferenceData"] = nil
	}
	return body
}

func attendeeList(emails []string, t Task) []map[string]any {
	out := []map[string]any{}
	for _, e := range emails {
		a := map[string]any{"email": e}
		if t.Contact != nil && strings.EqualFold(t.Contact.Email, e) {
			a["displayName"] = t.Contact.Name
		}
		out = append(out, a)
	}
	return out
}

func cleanGuests(list []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, g := range list {
		g = strings.ToLower(strings.TrimSpace(g))
		if g == "" || seen[g] {
			continue
		}
		a, err := mail.ParseAddress(g)
		if err != nil || a.Address != g || !strings.Contains(g[strings.IndexByte(g, '@'):], ".") {
			return nil, &FieldError{"guests", "Confira o e-mail “" + g + "”."}
		}
		seen[g] = true
		out = append(out, g)
	}
	if len(out) > 30 {
		return nil, &FieldError{"guests", "Convide até 30 pessoas."}
	}
	return out, nil
}

// calendarTouched: the change matters to the event (completing a task doesn't).
func calendarTouched(f TaskFields) bool {
	return f.Kind != nil || f.Title != nil || f.Notes != nil || f.DueAt != nil || f.DurationMin != nil || f.DealID != nil ||
		f.ContactID != nil || f.OrganizationID != nil || f.Calendar != nil || f.Meet != nil || f.InviteContact != nil || f.Guests != nil || f.OwnerID != nil
}

// syncTaskEvent creates, updates or removes the task's Google Agenda event as
// f asks. The task is already saved: a Google problem becomes a warning, never
// a failed save.
func (s *Service) syncTaskEvent(ctx context.Context, u auth.User, t Task, f TaskFields) Task {
	companyID := u.CompanyID
	if s.pg == nil {
		return t
	}
	want := t.eventID != ""
	if f.Calendar != nil {
		want = *f.Calendar
	}
	if !want && t.eventID == "" {
		return t
	}
	warn := func(msg string, err error) Task {
		if err != nil {
			s.log.Warn("google calendar", "task", t.ID, "err", err)
		}
		t.Warning = msg
		return t
	}
	if s.google == nil {
		return warn("A tarefa foi salva só no CRM: o Google Agenda não está configurado no servidor.", nil)
	}
	// The event lives in the agenda of whoever has it; a new one goes to the owner's.
	userID := t.googleUser
	if userID == "" || t.eventID == "" {
		if t.Owner == nil {
			return warn("A tarefa foi salva só no CRM: ela não tem responsável.", nil)
		}
		userID = t.Owner.ID
	}
	acc, token, err := s.googleAccess(ctx, companyID, userID)
	switch {
	case errors.Is(err, ErrGoogleNotLinked):
		if t.eventID != "" && !want {
			_ = s.pg.setTaskEvent(ctx, companyID, t.ID, "", "", "", "", nil)
			t.Calendar, t.eventID = nil, ""
			return t
		}
		who := "você ainda não conectou"
		if t.Owner != nil && t.Owner.ID != u.ID {
			who = t.Owner.Name + " ainda não conectou"
		}
		return warn("A tarefa foi salva só no CRM: "+who+" o Google Agenda.", nil)
	case errors.Is(err, ErrGoogleExpired):
		return warn("A tarefa foi salva só no CRM: a conexão com o Google Agenda expirou. Conecte de novo em Integrações.", err)
	case err != nil:
		return warn("A tarefa foi salva, mas o Google Agenda não respondeu. Tente salvar de novo daqui a pouco.", err)
	}
	cal := "/calendars/" + url.PathEscape(acc.CalendarID) + "/events"

	if !want {
		err := s.google.call(ctx, token, http.MethodDelete, cal+"/"+url.PathEscape(t.eventID)+"?sendUpdates=all", nil, nil)
		if err != nil && !errors.Is(err, errGoogleEventGone) {
			return warn("A tarefa foi salva, mas não consegui tirar o evento do Google Agenda.", err)
		}
		_ = s.pg.setTaskEvent(ctx, companyID, t.ID, "", "", "", "", nil)
		t.Calendar, t.eventID, t.googleUser = nil, "", ""
		return t
	}

	// Who is invited: the contact (if asked) plus extra guests; unchanged otherwise.
	attendees := t.attendees
	if f.InviteContact != nil || f.Guests != nil {
		var next []string
		invite := f.InviteContact != nil && *f.InviteContact
		if f.InviteContact == nil && t.Contact != nil && t.Contact.Email != "" {
			invite = containsFold(t.attendees, t.Contact.Email)
		}
		if invite {
			if t.Contact == nil || t.Contact.Email == "" {
				t.Warning = "O evento foi criado, mas o contato não tem e-mail para receber o convite."
			} else {
				next = append(next, strings.ToLower(t.Contact.Email))
			}
		}
		guests := []string{}
		if f.Guests != nil {
			guests = *f.Guests
		} else {
			for _, a := range t.attendees {
				if t.Contact == nil || !strings.EqualFold(a, t.Contact.Email) {
					guests = append(guests, a)
				}
			}
		}
		for _, g := range guests {
			if !containsFold(next, g) {
				next = append(next, g)
			}
		}
		attendees = next
	}
	hadMeet := t.meetURL != ""
	meet := hadMeet
	if f.Meet != nil {
		meet = *f.Meet
	}
	body := s.eventBody(t, attendees, meet, meet && !(hadMeet && t.eventID != ""))
	send := "none"
	if len(attendees) > 0 || len(t.attendees) > 0 {
		send = "all"
	}
	q := "?conferenceDataVersion=1&sendUpdates=" + send
	var out gEventOut
	err = errGoogleEventGone
	if t.eventID != "" {
		err = s.google.call(ctx, token, http.MethodPatch, cal+"/"+url.PathEscape(t.eventID)+q, body, &out)
	}
	if errors.Is(err, errGoogleEventGone) {
		if meet {
			body = s.eventBody(t, attendees, true, true)
		}
		err = s.google.call(ctx, token, http.MethodPost, cal+q, body, &out)
	}
	var ge *googleError
	switch {
	case errors.As(err, &ge) && ge.Status == http.StatusForbidden && strings.Contains(strings.ToLower(ge.Message), "has not been used"):
		return warn("A tarefa foi salva só no CRM: a API do Google Agenda não está ativada no projeto do Google.", err)
	case errors.As(err, &ge) && (ge.Status == http.StatusUnauthorized || ge.Status == http.StatusForbidden):
		return warn("A tarefa foi salva só no CRM: o Google não deixou criar o evento. Conecte o Google Agenda de novo em Integrações.", err)
	case err != nil:
		return warn("A tarefa foi salva, mas o Google Agenda não respondeu. Tente salvar de novo daqui a pouco.", err)
	}
	// The Meet room can take a moment to be ready.
	if meet && out.HangoutLink == "" && out.ID != "" {
		time.Sleep(1200 * time.Millisecond)
		var again gEventOut
		if s.google.call(ctx, token, http.MethodGet, cal+"/"+url.PathEscape(out.ID), nil, &again) == nil {
			out.HangoutLink = again.HangoutLink
		}
	}
	meetURL := ""
	if meet {
		meetURL = out.HangoutLink
		if meetURL == "" {
			meetURL = t.meetURL
		}
	}
	if err := s.pg.setTaskEvent(ctx, companyID, t.ID, userID, out.ID, out.HTMLLink, meetURL, attendees); err != nil {
		return warn("O evento foi criado no Google Agenda, mas não consegui guardar o link dele.", err)
	}
	if attendees == nil {
		attendees = []string{}
	}
	t.eventID, t.googleUser, t.meetURL, t.attendees = out.ID, userID, meetURL, attendees
	t.Calendar = &TaskEvent{UserID: userID, URL: out.HTMLLink, MeetURL: meetURL, Attendees: attendees}
	return t
}

func containsFold(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// dropTaskEvent removes a deleted task's event (cancelling the guests'
// invitations) but remembers who and with whom, so a restore brings it back.
func (s *Service) dropTaskEvent(ctx context.Context, companyID string, t Task) {
	if s.google == nil || t.eventID == "" {
		return
	}
	acc, token, err := s.googleAccess(ctx, companyID, t.googleUser)
	if err == nil {
		err = s.google.call(ctx, token, http.MethodDelete, "/calendars/"+url.PathEscape(acc.CalendarID)+"/events/"+url.PathEscape(t.eventID)+"?sendUpdates=all", nil, nil)
	}
	if err != nil && !errors.Is(err, errGoogleEventGone) {
		s.log.Warn("google calendar: delete event", "task", t.ID, "err", err)
	}
	_ = s.pg.setTaskEvent(ctx, companyID, t.ID, t.googleUser, "", "", t.meetURL, t.attendees)
}
