package crm

// Caixa de entrada única do WhatsApp: uma conversa por contato, com
// responsável, situação (aberta ou resolvida), quem escreveu por último e
// quantas mensagens ainda não foram lidas.
//
// The conversation row is kept in the same transaction that stores each
// message (syncConversation), so the list never disagrees with the chat.
// "Lida" is per conversation: its responsável reads it; someone only peeking
// at another person's conversation (a manager) doesn't clear the counter.

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

// InboxItem is one line of the inbox: a contact who has messages.
type InboxItem struct {
	Contact       ContactRef `json:"contact"`
	AssignedTo    *Person    `json:"assignedTo"`
	Status        string     `json:"status"` // open | resolved
	LastMessageAt time.Time  `json:"lastMessageAt"`
	LastInAt      *time.Time `json:"lastInAt"`
	LastOutAt     *time.Time `json:"lastOutAt"`
	LastDirection string     `json:"lastDirection"`
	Preview       string     `json:"preview"`
	// WaitingSince: the client's first message still unanswered (nil = answered).
	WaitingSince *time.Time `json:"waitingSince"`
	Unread       int        `json:"unread"`
	// Deal: the contact's open negotiation, when the viewer can open it.
	Deal *Ref `json:"deal"`
	// DealWith: the colleague who has the contact's negotiation, when a
	// seller can't open it (so they don't create a second one).
	DealWith string `json:"dealWith,omitempty"`

	dealOwner string
}

type InboxCounts struct {
	Mine       int `json:"mine"`
	Unassigned int `json:"unassigned"`
	Waiting    int `json:"waiting"`
	All        int `json:"all"`
	Resolved   int `json:"resolved"`
	// Unread: conversations with unread messages that are mine or nobody's.
	Unread int `json:"unread"`
}

// InboxFilter: View is mine | unassigned | waiting | all | resolved.
type InboxFilter struct {
	View  string
	Query string
	// Me is the viewer; Seller narrows to their own and unassigned conversations.
	Me     string
	Seller bool
	Limit  int
}

var inboxViews = map[string]bool{"mine": true, "unassigned": true, "waiting": true, "all": true, "resolved": true}

/* ── Keeping the conversation in step with the messages ────────────────── */

// syncConversation recomputes a contact's conversation from its WhatsApp
// messages. incoming: a client message just arrived (one more unread, the
// conversation opens again); answered: the company just wrote (all read).
func syncConversation(ctx context.Context, q querier, companyID, contactID string, incoming, answered bool) error {
	_, err := q.Exec(ctx, `
		WITH s AS (
			SELECT max(sent_at) AS last_at,
			       max(sent_at) FILTER (WHERE direction = 'in') AS last_in,
			       max(sent_at) FILTER (WHERE direction = 'out' AND status <> 'failed') AS last_out
			FROM crm_messages WHERE contact_id = $2 AND channel = 'whatsapp'
		), l AS (
			SELECT direction, left(body, 200) AS body FROM crm_messages WHERE contact_id = $2 AND channel = 'whatsapp'
			ORDER BY sent_at DESC, created_at DESC LIMIT 1
		), w AS (
			SELECT min(m.sent_at) AS since FROM crm_messages m, s
			WHERE m.contact_id = $2 AND m.channel = 'whatsapp' AND m.direction = 'in' AND m.sent_at > coalesce(s.last_out, '-infinity')
		)
		INSERT INTO crm_conversations AS c (company_id, contact_id, assigned_to, last_message_at, last_in_at, last_out_at,
		                                    last_direction, last_preview, waiting_since, unread_count)
		SELECT $1, $2,
		       coalesce((SELECT d.owner_id FROM crm_deals d WHERE d.contact_id = $2 AND d.status = 'open' AND d.deleted_at IS NULL
		                 ORDER BY d.updated_at DESC LIMIT 1), (SELECT owner_id FROM crm_contacts WHERE id = $2)),
		       s.last_at, s.last_in, s.last_out, l.direction, l.body, w.since, CASE WHEN $3 THEN 1 ELSE 0 END
		FROM s, l, w
		ON CONFLICT (contact_id) DO UPDATE SET
			last_message_at = EXCLUDED.last_message_at,
			last_in_at = EXCLUDED.last_in_at,
			last_out_at = EXCLUDED.last_out_at,
			last_direction = EXCLUDED.last_direction,
			last_preview = EXCLUDED.last_preview,
			waiting_since = EXCLUDED.waiting_since,
			-- A new wait gets its own alert; the same wait keeps the one it had.
			waiting_alerted_at = CASE WHEN EXCLUDED.waiting_since IS NOT DISTINCT FROM c.waiting_since THEN c.waiting_alerted_at END,
			unread_count = CASE WHEN $3 THEN c.unread_count + 1 WHEN $4 THEN 0 ELSE c.unread_count END,
			status = CASE WHEN $3 THEN 'open' ELSE c.status END,
			updated_at = now()`, companyID, contactID, incoming, answered)
	return err
}

/* ── Store ──────────────────────────────────────────────────────────────── */

const inboxSelect = `
	SELECT ct.id::text, ct.name, coalesce(ct.phone, ''), coalesce(ct.email::text, ''),
	       c.assigned_to::text, u.name, u.picture_url,
	       c.status, c.last_message_at, c.last_in_at, c.last_out_at, c.last_direction, c.last_preview,
	       c.waiting_since, c.unread_count, d.id, d.title, coalesce(d.owner_id::text, ''), coalesce(du.name, '')
	FROM crm_conversations c
	JOIN crm_contacts ct ON ct.id = c.contact_id AND ct.deleted_at IS NULL
	LEFT JOIN users u ON u.id = c.assigned_to
	LEFT JOIN LATERAL (
		SELECT id::text, title, owner_id FROM crm_deals
		WHERE contact_id = c.contact_id AND status = 'open' AND deleted_at IS NULL
		ORDER BY (owner_id::text = $3) DESC, updated_at DESC LIMIT 1
	) d ON true
	LEFT JOIN users du ON du.id = d.owner_id`

func scanInbox(r pgx.Row) (InboxItem, error) {
	var it InboxItem
	var uid, uname, upic, did, dtitle *string
	var downer string
	err := r.Scan(&it.Contact.ID, &it.Contact.Name, &it.Contact.Phone, &it.Contact.Email, &uid, &uname, &upic,
		&it.Status, &it.LastMessageAt, &it.LastInAt, &it.LastOutAt, &it.LastDirection, &it.Preview,
		&it.WaitingSince, &it.Unread, &did, &dtitle, &downer, &it.DealWith)
	it.dealOwner = downer
	if errors.Is(err, pgx.ErrNoRows) {
		return it, ErrNotFound
	}
	it.AssignedTo = person(uid, uname, upic)
	it.Deal = refOf(did, dtitle)
	return it, err
}

// forViewer hides a negotiation a seller can't open, saying whose it is.
func forViewer(it InboxItem, seller bool, me string) InboxItem {
	if it.Deal != nil && seller && it.dealOwner != me {
		it.Deal = nil
		it.DealWith = firstNonEmpty(it.DealWith, "outra pessoa")
	} else {
		it.DealWith = ""
	}
	return it
}

// visibleTo: $2 seller, $3 me. Sellers see their own and unassigned ones.
const inboxVisible = ` AND (NOT $2 OR c.assigned_to IS NULL OR c.assigned_to::text = $3)`

func (s *PgStore) Inbox(ctx context.Context, companyID string, f InboxFilter) ([]InboxItem, InboxCounts, error) {
	var counts InboxCounts
	where := ` WHERE c.company_id = $1` + inboxVisible
	args := []any{companyID, f.Seller, f.Me}
	if t := searchTerm(f.Query); t != "" {
		args = append(args, t)
		where += ` AND ct.search_text LIKE '%' || crm_norm($4) || '%'`
	}
	order := ` ORDER BY c.last_message_at DESC`
	switch f.View {
	case "mine":
		where += ` AND c.status = 'open' AND c.assigned_to::text = $3`
	case "unassigned":
		where += ` AND c.status = 'open' AND c.assigned_to IS NULL`
	case "waiting":
		where += ` AND c.status = 'open' AND c.waiting_since IS NOT NULL`
		order = ` ORDER BY c.waiting_since, c.last_message_at DESC`
	case "resolved":
		where += ` AND c.status = 'resolved'`
	default:
		where += ` AND c.status = 'open'`
	}
	rows, err := s.db.Query(ctx, inboxSelect+where+order+` LIMIT `+strconv.Itoa(f.Limit), args...)
	if err != nil {
		return nil, counts, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (InboxItem, error) {
		it, err := scanInbox(r)
		return forViewer(it, f.Seller, f.Me), err
	})
	if err != nil {
		return nil, counts, err
	}
	if items == nil {
		items = []InboxItem{}
	}
	counts, err = s.InboxCounts(ctx, companyID, f.Seller, f.Me)
	return items, counts, err
}

// InboxCounts: how many conversations each view has, for the tabs and badges.
func (s *PgStore) InboxCounts(ctx context.Context, companyID string, seller bool, me string) (InboxCounts, error) {
	var counts InboxCounts
	err := s.db.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE c.status = 'open' AND c.assigned_to::text = $3),
			count(*) FILTER (WHERE c.status = 'open' AND c.assigned_to IS NULL),
			count(*) FILTER (WHERE c.status = 'open' AND c.waiting_since IS NOT NULL),
			count(*) FILTER (WHERE c.status = 'open'),
			count(*) FILTER (WHERE c.status = 'resolved'),
			count(*) FILTER (WHERE c.unread_count > 0 AND (c.assigned_to IS NULL OR c.assigned_to::text = $3))
		FROM crm_conversations c JOIN crm_contacts ct ON ct.id = c.contact_id AND ct.deleted_at IS NULL
		WHERE c.company_id = $1`+inboxVisible, companyID, seller, me).
		Scan(&counts.Mine, &counts.Unassigned, &counts.Waiting, &counts.All, &counts.Resolved, &counts.Unread)
	return counts, err
}

// InboxItem is one conversation, or ErrNotFound (none, or not visible).
func (s *PgStore) InboxItem(ctx context.Context, companyID, contactID string, seller bool, me string) (InboxItem, error) {
	it, err := scanInbox(s.db.QueryRow(ctx, inboxSelect+` WHERE c.company_id = $1`+inboxVisible+` AND c.contact_id = $4`,
		companyID, seller, me, contactID))
	return forViewer(it, seller, me), err
}

// ConversationOwner: who the contact's conversation is with ("" = nobody or no conversation).
func (s *PgStore) ConversationOwner(ctx context.Context, companyID, contactID string) (id, name string, err error) {
	err = s.db.QueryRow(ctx, `SELECT coalesce(c.assigned_to::text, ''), coalesce(u.name, '') FROM crm_conversations c
		LEFT JOIN users u ON u.id = c.assigned_to WHERE c.company_id = $1 AND c.contact_id = $2`, companyID, contactID).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return id, name, err
}

// MarkConversationRead clears the counter when its responsável (or anyone,
// while it has none) reads it.
func (s *PgStore) MarkConversationRead(ctx context.Context, companyID, contactID, me string) error {
	_, err := s.db.Exec(ctx, `UPDATE crm_conversations SET unread_count = 0
		WHERE company_id = $1 AND contact_id = $2 AND unread_count > 0 AND (assigned_to IS NULL OR assigned_to::text = $3)`,
		companyID, contactID, me)
	return err
}

// AssignConversation hands the conversation to someone ("" = nobody).
func (s *PgStore) AssignConversation(ctx context.Context, companyID string, a Actor, contactID, userID string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if userID != "" {
			if err := belongs(ctx, tx, "users", companyID, userID); err != nil {
				return err
			}
		}
		var name, prev string
		err := tx.QueryRow(ctx, `SELECT ct.name, coalesce(c.assigned_to::text, '') FROM crm_conversations c
			JOIN crm_contacts ct ON ct.id = c.contact_id
			WHERE c.company_id = $1 AND c.contact_id = $2 FOR UPDATE OF c`, companyID, contactID).Scan(&name, &prev)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if prev == userID {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE crm_conversations SET assigned_to = $3, updated_at = now()
			WHERE company_id = $1 AND contact_id = $2`, companyID, contactID, nz(&userID)); err != nil {
			return err
		}
		data := map[string]any{"target": name, "toId": userID}
		if userID != "" {
			var to string
			_ = tx.QueryRow(ctx, `SELECT name FROM users WHERE id = $1`, userID).Scan(&to)
			data["to"] = to
		}
		return emit(ctx, tx, companyID, a, "contact", contactID, "conversation.assigned", data)
	})
}

// SetConversationStatus resolves a conversation, or opens it again.
func (s *PgStore) SetConversationStatus(ctx context.Context, companyID string, a Actor, contactID, status string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var name string
		err := tx.QueryRow(ctx, `UPDATE crm_conversations c SET status = $3, updated_at = now(),
				unread_count = CASE WHEN $3 = 'resolved' THEN 0 ELSE c.unread_count END
			FROM crm_contacts ct WHERE c.company_id = $1 AND c.contact_id = $2 AND ct.id = c.contact_id AND c.status <> $3
			RETURNING ct.name`, companyID, contactID, status).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already so (or gone: the caller checked it exists)
		} else if err != nil {
			return err
		}
		typ := "conversation.resolved"
		if status == "open" {
			typ = "conversation.reopened"
		}
		return emit(ctx, tx, companyID, a, "contact", contactID, typ, map[string]any{"target": name})
	})
}

// CompanySettings are the CRM settings that belong to the whole company.
type CompanySettings struct {
	ReplyAlertMinutes int `json:"replyAlertMinutes"`
}

func (s *PgStore) CompanySettings(ctx context.Context, companyID string) (CompanySettings, error) {
	cs := CompanySettings{ReplyAlertMinutes: 30}
	err := s.db.QueryRow(ctx, `SELECT reply_alert_minutes FROM crm_settings WHERE company_id = $1`, companyID).Scan(&cs.ReplyAlertMinutes)
	if errors.Is(err, pgx.ErrNoRows) {
		return cs, nil
	}
	return cs, err
}

func (s *PgStore) SetReplyAlert(ctx context.Context, companyID string, minutes int) error {
	_, err := s.db.Exec(ctx, `INSERT INTO crm_settings (company_id, reply_alert_minutes) VALUES ($1, $2)
		ON CONFLICT (company_id) DO UPDATE SET reply_alert_minutes = EXCLUDED.reply_alert_minutes, updated_at = now()`, companyID, minutes)
	return err
}

/* ── Service ────────────────────────────────────────────────────────────── */

func (s *Service) Inbox(ctx context.Context, u auth.User, f InboxFilter) ([]InboxItem, InboxCounts, error) {
	pg, err := s.pgStore()
	if err != nil {
		return nil, InboxCounts{}, err
	}
	if !inboxViews[f.View] {
		f.View = "all"
	}
	f.Query = strings.TrimSpace(f.Query)
	if len([]rune(f.Query)) > 100 {
		f.Query = string([]rune(f.Query)[:100])
	}
	f.Me, f.Seller = u.ID, !seesAll(u)
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 200
	}
	return pg.Inbox(ctx, u.CompanyID, f)
}

func (s *Service) InboxCounts(ctx context.Context, u auth.User) (InboxCounts, error) {
	pg, err := s.pgStore()
	if err != nil {
		return InboxCounts{}, err
	}
	return pg.InboxCounts(ctx, u.CompanyID, !seesAll(u), u.ID)
}

// conversation loads a conversation the user may act on.
func (s *Service) conversation(ctx context.Context, u auth.User, contactID string) (InboxItem, error) {
	pg, err := s.pgStore()
	if err != nil {
		return InboxItem{}, err
	}
	return pg.InboxItem(ctx, u.CompanyID, contactID, !seesAll(u), u.ID)
}

func (s *Service) ReadConversation(ctx context.Context, u auth.User, contactID string) error {
	if _, err := s.conversation(ctx, u, contactID); err != nil {
		return err
	}
	return s.pg.MarkConversationRead(ctx, u.CompanyID, contactID, u.ID)
}

// ConversationChange: AssignedTo nil = keep, "" = nobody; Status open | resolved.
type ConversationChange struct {
	AssignedTo *string `json:"assignedTo"`
	Status     *string `json:"status"`
}

func (s *Service) UpdateConversation(ctx context.Context, u auth.User, contactID string, c ConversationChange) (InboxItem, error) {
	if c.AssignedTo == nil && c.Status == nil {
		return InboxItem{}, ErrNothingChanged
	}
	if c.AssignedTo != nil && *c.AssignedTo != "" && !IsID(*c.AssignedTo) {
		return InboxItem{}, ErrInvalidRef
	}
	if c.Status != nil && *c.Status != "open" && *c.Status != "resolved" {
		return InboxItem{}, &FieldError{"status", "Situação inválida."}
	}
	if _, err := s.conversation(ctx, u, contactID); err != nil {
		return InboxItem{}, err
	}
	if c.AssignedTo != nil {
		if err := s.pg.AssignConversation(ctx, u.CompanyID, actorOf(u), contactID, *c.AssignedTo); err != nil {
			return InboxItem{}, err
		}
	}
	if c.Status != nil {
		if err := s.pg.SetConversationStatus(ctx, u.CompanyID, actorOf(u), contactID, *c.Status); err != nil {
			return InboxItem{}, err
		}
	}
	// A seller who passed the conversation on no longer sees it: say so with a zero value.
	it, err := s.conversation(ctx, u, contactID)
	if errors.Is(err, ErrNotFound) {
		return InboxItem{Contact: ContactRef{ID: contactID}, Status: "gone"}, nil
	}
	return it, err
}

func (s *Service) CompanySettings(ctx context.Context, u auth.User) (CompanySettings, error) {
	pg, err := s.pgStore()
	if err != nil {
		return CompanySettings{}, err
	}
	return pg.CompanySettings(ctx, u.CompanyID)
}

// CompanySettingsChange: nil = keep.
type CompanySettingsChange struct {
	ReplyAlertMinutes *int `json:"replyAlertMinutes"`
}

func (s *Service) UpdateCompanySettings(ctx context.Context, u auth.User, c CompanySettingsChange) (CompanySettings, error) {
	if err := canConfigure(u); err != nil {
		return CompanySettings{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return CompanySettings{}, err
	}
	if m := c.ReplyAlertMinutes; m != nil {
		if *m != 0 && (*m < 5 || *m > 1440) {
			return CompanySettings{}, &FieldError{"replyAlertMinutes", "Use de 5 a 1.440 minutos (24 horas), ou desligue o aviso."}
		}
		if err := pg.SetReplyAlert(ctx, u.CompanyID, *m); err != nil {
			return CompanySettings{}, err
		}
	}
	return pg.CompanySettings(ctx, u.CompanyID)
}

/* ── HTTP ───────────────────────────────────────────────────────────────── */

func (h *Handler) inboxRoutes(handle func(string, httpx.HandlerFunc)) {
	handle("GET /api/crm/inbox", h.inbox)
	handle("GET /api/crm/inbox/summary", h.inboxSummary)
	handle("GET /api/crm/inbox/{id}", h.inboxItem)
	handle("POST /api/crm/inbox/{id}/read", h.inboxRead)
	handle("PATCH /api/crm/inbox/{id}", h.inboxUpdate)
	handle("GET /api/crm/company-settings", h.companySettings)
	handle("PATCH /api/crm/company-settings", h.updateCompanySettings)
}

func (h *Handler) inbox(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	items, counts, err := h.svc.Inbox(r.Context(), actor(r), InboxFilter{View: q.Get("view"), Query: q.Get("q")})
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"conversations": items, "counts": counts})
	return nil
}

func (h *Handler) inboxSummary(w http.ResponseWriter, r *http.Request) error {
	c, err := h.svc.InboxCounts(r.Context(), actor(r))
	return write(w, http.StatusOK, "counts", c, err)
}

func (h *Handler) inboxItem(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	it, err := h.svc.conversation(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "conversation", it, err)
}

func (h *Handler) inboxRead(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := h.svc.ReadConversation(r.Context(), actor(r), id); err != nil {
		return mapErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) inboxUpdate(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in ConversationChange
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	it, err := h.svc.UpdateConversation(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "conversation", it, err)
}

func (h *Handler) companySettings(w http.ResponseWriter, r *http.Request) error {
	cs, err := h.svc.CompanySettings(r.Context(), actor(r))
	return write(w, http.StatusOK, "settings", cs, err)
}

func (h *Handler) updateCompanySettings(w http.ResponseWriter, r *http.Request) error {
	var in CompanySettingsChange
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	cs, err := h.svc.UpdateCompanySettings(r.Context(), actor(r), in)
	return write(w, http.StatusOK, "settings", cs, err)
}
