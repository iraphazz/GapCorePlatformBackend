package crm

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

type Handler struct {
	svc   *Service
	auth  *auth.Handler
	log   *slog.Logger
	hooks *httpx.Limiter
}

func NewHandler(svc *Service, authHTTP *auth.Handler, log *slog.Logger) *Handler {
	// Per link: bursts of 60, refilling one per second.
	return &Handler{svc: svc, auth: authHTTP, log: log, hooks: httpx.NewLimiter(time.Second, 60)}
}

// Routes: everything behind RequireModule("crm"); sellers are narrowed to
// their own negotiations inside the service.
func (h *Handler) Routes(mux *http.ServeMux) {
	guard := h.auth.RequireModule("crm")
	handle := func(pattern string, fn httpx.HandlerFunc) {
		mux.Handle(pattern, guard(httpx.Handle(h.log, fn)))
	}
	handle("GET /api/crm/bootstrap", h.bootstrap)
	handle("GET /api/crm/world", h.worldAdded)
	handle("POST /api/crm/world", h.worldAdd)
	handle("GET /api/crm/cnpj/{cnpj}", h.cnpj)

	handle("GET /api/crm/deals", h.deals)
	handle("POST /api/crm/deals", h.createDeal)
	handle("GET /api/crm/deals/{id}", h.deal)
	handle("PATCH /api/crm/deals/{id}", h.updateDeal)
	handle("POST /api/crm/deals/{id}/win", h.win)
	handle("POST /api/crm/deals/{id}/lose", h.lose)
	handle("POST /api/crm/deals/{id}/reopen", h.reopen)
	handle("DELETE /api/crm/deals/{id}", h.trash(h.svc.SetDealDeleted, true))
	handle("POST /api/crm/deals/{id}/restore", h.trash(h.svc.SetDealDeleted, false))

	handle("GET /api/crm/contacts", h.contacts)
	handle("POST /api/crm/contacts", h.createContact)
	handle("GET /api/crm/contacts/{id}", h.contact)
	handle("PATCH /api/crm/contacts/{id}", h.updateContact)
	handle("DELETE /api/crm/contacts/{id}", h.trash(h.svc.SetContactDeleted, true))
	handle("POST /api/crm/contacts/{id}/restore", h.trash(h.svc.SetContactDeleted, false))

	handle("GET /api/crm/organizations", h.organizations)
	handle("POST /api/crm/organizations", h.createOrganization)
	handle("GET /api/crm/organizations/{id}", h.organization)
	handle("PATCH /api/crm/organizations/{id}", h.updateOrganization)
	handle("POST /api/crm/organizations/{id}/enrich", h.enrich)
	handle("DELETE /api/crm/organizations/{id}", h.trash(h.svc.SetOrganizationDeleted, true))
	handle("POST /api/crm/organizations/{id}/restore", h.trash(h.svc.SetOrganizationDeleted, false))

	handle("GET /api/crm/integrations", h.hub)
	handle("POST /api/crm/integrations", h.createIntegration)
	handle("PATCH /api/crm/integrations/{id}", h.updateIntegration)
	handle("DELETE /api/crm/integrations/{id}", h.deleteIntegration)
	handle("POST /api/crm/integrations/{id}/rotate", h.rotateLink)
	handle("POST /api/crm/integrations/{id}/test", h.testSend)
	handle("GET /api/crm/integrations/{id}/logs", h.integrationLogs)
	handle("PUT /api/crm/integrations/receita", h.setReceita)
	handle("POST /api/crm/import", h.importRows)
	handle("POST /api/crm/preview-fields", h.previewFields)

	handle("GET /api/crm/integrations/{id}/whatsapp", h.waState)
	handle("POST /api/crm/integrations/{id}/whatsapp/connect", h.waConnect)
	handle("POST /api/crm/integrations/{id}/whatsapp/logout", h.waLogout)
	handle("POST /api/crm/integrations/{id}/whatsapp/test", h.waTest)
	handle("GET /api/crm/contacts/{id}/messages", h.conversation)
	handle("POST /api/crm/contacts/{id}/messages", h.sendMessage)

	// Public: other systems post here; the secret in the link is the credential.
	mux.Handle("POST /api/hooks/{token}", httpx.Handle(h.log, h.receiveHook))
	// Meta checks the link with a GET before sending messages.
	mux.Handle("GET /api/hooks/{token}", httpx.Handle(h.log, h.verifyHook))
	// Agenda: Google Agenda, Outlook and iPhone subscribe to this link.
	mux.Handle("GET /api/calendar/{token}", httpx.Handle(h.log, h.calendar))

	h.extRoutes(handle)
	h.inboxRoutes(handle)
	h.automationRoutes(handle)
	h.aiRoutes(handle)
	h.proposalRoutes(mux, handle)
	h.goalRoutes(handle)

	for path, entity := range map[string]string{"deals": "deal", "contacts": "contact", "organizations": "organization"} {
		handle("GET /api/crm/"+path+"/{id}/timeline", h.timeline(entity))
		handle("POST /api/crm/"+path+"/{id}/notes", h.addNote(entity))
	}
}

/* ── Errors ─────────────────────────────────────────────────────────────── */

var (
	errMissing      = httpx.NewError(http.StatusNotFound, "not_found", "Não encontramos esse registro. Ele pode ter sido excluído.")
	errBadRef       = httpx.NewError(http.StatusBadRequest, "invalid_reference", "Algum item escolhido não existe mais. Atualize a página e tente de novo.")
	errDupCNPJ      = httpx.NewError(http.StatusConflict, "duplicate_cnpj", "Já existe uma empresa cadastrada com esse CNPJ.").WithField("cnpj")
	errNotOpen      = httpx.NewError(http.StatusConflict, "deal_closed", "Essa negociação já foi finalizada. Reabra para mudar.")
	errNoChange     = httpx.NewError(http.StatusBadRequest, "nothing_to_change", "Nada para salvar.")
	errLookupDown   = httpx.NewError(http.StatusServiceUnavailable, "lookup_unavailable", "Não conseguimos consultar a Receita agora. Tente de novo em instantes.")
	errCNPJAbsent   = httpx.NewError(http.StatusNotFound, "cnpj_not_found", "Não encontramos esse CNPJ na Receita.").WithField("cnpj")
	errNoPermission = httpx.NewError(http.StatusForbidden, "forbidden", "Só administradores e gestores podem mudar isso.")
	errHookMissing  = httpx.NewError(http.StatusNotFound, "not_found", "Link inválido ou desativado.")
	errHookPaused   = httpx.NewError(http.StatusConflict, "paused", "Esta conexão está pausada no GapCore.")
	errHookPayload  = httpx.NewError(http.StatusBadRequest, "bad_payload", "Não entendemos os dados. Envie JSON ou um formulário.")
	errHookBusy     = httpx.NewError(http.StatusTooManyRequests, "rate_limited", "Muitos envios seguidos. Aguarde um instante.")
)

func mapErr(err error) error {
	var fe *FieldError
	switch {
	case errors.As(err, &fe):
		return httpx.NewError(http.StatusBadRequest, "invalid_field", fe.Message).WithField(fe.Field)
	case errors.Is(err, ErrNotFound):
		return errMissing
	case errors.Is(err, ErrInvalidRef):
		return errBadRef
	case errors.Is(err, ErrDuplicateCNPJ):
		return errDupCNPJ
	case errors.Is(err, ErrNotOpen):
		return errNotOpen
	case errors.Is(err, ErrNothingChanged):
		return errNoChange
	case errors.Is(err, ErrLookupUnavailable):
		return errLookupDown
	case errors.Is(err, ErrForbidden):
		return errNoPermission
	case errors.Is(err, ErrInUse):
		return errInUse
	case errors.Is(err, ErrLastOne):
		return errLastOne
	}
	return err
}

func actor(r *http.Request) auth.User {
	u, _ := auth.UserFrom(r.Context())
	return u
}

// pathID returns the {id} segment, or a 404 when it isn't a UUID.
func pathID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !IsID(id) {
		return "", errMissing
	}
	return id, nil
}

func write(w http.ResponseWriter, status int, key string, v any, err error) error {
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, status, map[string]any{key: v})
	return nil
}

/* ── Handlers ───────────────────────────────────────────────────────────── */

func (h *Handler) bootstrap(w http.ResponseWriter, r *http.Request) error {
	b, err := h.svc.Bootstrap(r.Context(), actor(r))
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, b)
	return nil
}

func (h *Handler) cnpj(w http.ResponseWriter, r *http.Request) error {
	info, err := h.svc.LookupCNPJ(r.Context(), actor(r), r.PathValue("cnpj"))
	if errors.Is(err, ErrNotFound) {
		return errCNPJAbsent
	}
	return write(w, http.StatusOK, "company", info, err)
}

func (h *Handler) deals(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := DealFilter{
		PipelineID: q.Get("pipelineId"), Status: Status(q.Get("status")), Query: q.Get("q"),
		ContactID: q.Get("contactId"), OrganizationID: q.Get("organizationId"),
		OwnerID: q.Get("ownerId"), SourceID: q.Get("sourceId"), Attention: q.Get("attention"),
	}
	f.MinRating, _ = strconv.Atoi(q.Get("minRating"))
	for _, id := range []string{f.PipelineID, f.ContactID, f.OrganizationID, f.OwnerID, f.SourceID} {
		if id != "" && !IsID(id) {
			return httpx.ErrBadRequest
		}
	}
	if f.Status != "" && f.Status != StatusOpen && f.Status != StatusWon && f.Status != StatusLost {
		return httpx.ErrBadRequest
	}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	list, err := h.svc.Deals(r.Context(), actor(r), f)
	return write(w, http.StatusOK, "deals", list, err)
}

func (h *Handler) deal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	d, err := h.svc.Deal(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "deal", d, err)
}

func (h *Handler) createDeal(w http.ResponseWriter, r *http.Request) error {
	var in NewDeal
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	d, err := h.svc.CreateDeal(r.Context(), actor(r), in)
	return write(w, http.StatusCreated, "deal", d, err)
}

func (h *Handler) updateDeal(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in DealChange
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	d, err := h.svc.UpdateDeal(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "deal", d, err)
}

func (h *Handler) win(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	d, err := h.svc.Win(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "deal", d, err)
}

func (h *Handler) lose(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in struct {
		LossReasonID string `json:"lossReasonId"`
		Note         string `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	d, err := h.svc.Lose(r.Context(), actor(r), id, in.LossReasonID, in.Note)
	return write(w, http.StatusOK, "deal", d, err)
}

func (h *Handler) reopen(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	d, err := h.svc.Reopen(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "deal", d, err)
}

// trash serves DELETE (to the trash) and POST …/restore ("Desfazer").
func (h *Handler) trash(fn func(ctx context.Context, u auth.User, id string, deleted bool) error, deleted bool) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := pathID(r)
		if err != nil {
			return err
		}
		if err := fn(r.Context(), actor(r), id, deleted); err != nil {
			return mapErr(err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (h *Handler) contacts(w http.ResponseWriter, r *http.Request) error {
	f, err := listFilter(r)
	if err != nil {
		return err
	}
	list, err := h.svc.Contacts(r.Context(), actor(r), f)
	return write(w, http.StatusOK, "contacts", list, err)
}

func (h *Handler) contact(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	c, err := h.svc.Contact(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "contact", c, err)
}

func (h *Handler) createContact(w http.ResponseWriter, r *http.Request) error {
	var in ContactFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	c, err := h.svc.CreateContact(r.Context(), actor(r), in)
	return write(w, http.StatusCreated, "contact", c, err)
}

func (h *Handler) updateContact(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in ContactFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	c, err := h.svc.UpdateContact(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "contact", c, err)
}

func (h *Handler) organizations(w http.ResponseWriter, r *http.Request) error {
	f, err := listFilter(r)
	if err != nil {
		return err
	}
	list, err := h.svc.Organizations(r.Context(), actor(r), f)
	return write(w, http.StatusOK, "organizations", list, err)
}

func (h *Handler) organization(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	o, err := h.svc.Organization(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "organization", o, err)
}

func (h *Handler) createOrganization(w http.ResponseWriter, r *http.Request) error {
	var in OrganizationFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	o, err := h.svc.CreateOrganization(r.Context(), actor(r), in)
	return write(w, http.StatusCreated, "organization", o, err)
}

func (h *Handler) updateOrganization(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in OrganizationFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	o, err := h.svc.UpdateOrganization(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "organization", o, err)
}

func (h *Handler) enrich(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	res, err := h.svc.Enrich(r.Context(), actor(r), id)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, res)
	return nil
}

func (h *Handler) timeline(entity string) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := pathID(r)
		if err != nil {
			return err
		}
		t, err := h.svc.Timeline(r.Context(), actor(r), entity, id)
		if err != nil {
			return mapErr(err)
		}
		httpx.WriteJSON(w, http.StatusOK, t)
		return nil
	}
}

func (h *Handler) addNote(entity string) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := pathID(r)
		if err != nil {
			return err
		}
		var in struct {
			Body string `json:"body"`
		}
		if err := httpx.DecodeJSON(w, r, &in); err != nil {
			return err
		}
		n, err := h.svc.AddNote(r.Context(), actor(r), entity, id, in.Body)
		return write(w, http.StatusCreated, "note", n, err)
	}
}

/* ── Integrações ────────────────────────────────────────────────────────── */

func (h *Handler) hub(w http.ResponseWriter, r *http.Request) error {
	hub, err := h.svc.Hub(r.Context(), actor(r))
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, hub)
	return nil
}

func (h *Handler) createIntegration(w http.ResponseWriter, r *http.Request) error {
	var in NewIntegration
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	c, err := h.svc.CreateIntegration(r.Context(), actor(r), in)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusCreated, c)
	return nil
}

func (h *Handler) updateIntegration(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in IntegrationChange
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	i, err := h.svc.UpdateIntegration(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "integration", i, err)
}

func (h *Handler) deleteIntegration(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := h.svc.DeleteIntegration(r.Context(), actor(r), id); err != nil {
		return mapErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) rotateLink(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	c, err := h.svc.RotateLink(r.Context(), actor(r), id)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, c)
	return nil
}

func (h *Handler) testSend(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	d, err := h.svc.TestSend(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "delivery", d, err)
}

func (h *Handler) integrationLogs(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	logs, err := h.svc.IntegrationLogs(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "logs", logs, err)
}

func (h *Handler) setReceita(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		On bool `json:"on"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	if err := h.svc.SetReceita(r.Context(), actor(r), in.On); err != nil {
		return mapErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// decodeLarge is DecodeJSON for bigger bodies (spreadsheets).
func decodeLarge(w http.ResponseWriter, r *http.Request, dst any, max int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return httpx.NewError(http.StatusBadRequest, "bad_request", "Arquivo grande demais ou em formato inválido.")
	}
	return nil
}

func (h *Handler) importRows(w http.ResponseWriter, r *http.Request) error {
	var in ImportRequest
	if err := decodeLarge(w, r, &in, 4<<20); err != nil {
		return err
	}
	sum, err := h.svc.Import(r.Context(), actor(r), in)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, sum)
	return nil
}

// previewFields shows, for a sample payload, which CRM field each key goes to.
func (h *Handler) previewFields(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Fields map[string]string `json:"fields"`
		Map    map[string]string `json:"map"`
	}
	if err := decodeLarge(w, r, &in, 256<<10); err != nil {
		return err
	}
	rec, used := MapFields(in.Fields, in.Map)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"record": rec, "targets": used})
	return nil
}

func (h *Handler) receiveHook(w http.ResponseWriter, r *http.Request) error {
	token := r.PathValue("token")
	if !h.hooks.Allow(token) {
		return errHookBusy
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 512<<10))
	if err != nil {
		return errHookPayload
	}
	res, err := h.svc.ReceiveHook(r.Context(), token, r.Header.Get("Content-Type"), r.Header, body)
	if isBrowserForm(r) && (err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrHookPaused) || errors.Is(err, ErrBadPayload)) {
		writeFormPage(w, r, err == nil && len(res.Errors) == 0)
		return nil
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return errHookMissing
	case errors.Is(err, ErrHookPaused):
		return errHookPaused
	case errors.Is(err, ErrBadPayload):
		return errHookPayload
	case errors.Is(err, ErrForbidden):
		return httpx.ErrForbidden
	case err != nil:
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": len(res.Errors) == 0, "received": res.Received, "results": res.Results, "errors": res.Errors})
	return nil
}

// isBrowserForm: a visitor submitting a plain HTML form on a site. Systems
// posting to the link don't ask for a page, so they keep getting JSON.
func isBrowserForm(r *http.Request) bool {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	form := strings.HasPrefix(ct, "application/x-www-form-urlencoded") || strings.HasPrefix(ct, "multipart/form-data")
	return form && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// writeFormPage is what the visitor sees after sending the form: never the
// JSON answer, which carries internal ids.
func writeFormPage(w http.ResponseWriter, r *http.Request, ok bool) {
	title, text, status := "Recebemos seus dados", "Obrigado! Em breve entraremos em contato.", http.StatusOK
	if !ok {
		title, text, status = "Não foi possível enviar", "Confira os dados e tente de novo.", http.StatusUnprocessableEntity
	}
	back := ""
	if u, err := url.Parse(r.Referer()); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
		back = `<a href="` + html.EscapeString(u.String()) + `">Voltar ao site</a>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<!doctype html><html lang="pt-BR"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>` + title +
		`</title><style>body{margin:0;min-height:100vh;display:grid;place-items:center;padding:24px;box-sizing:border-box;font:16px/1.5 system-ui,sans-serif;text-align:center;color:#1c1c22;background:#f5f5f7}h1{margin:0 0 8px;font-size:24px}p{margin:0 0 20px}a{color:inherit}</style></head><body><main><h1>` +
		title + `</h1><p>` + text + `</p>` + back + `</main></body></html>`))
}

/* ── WhatsApp ───────────────────────────────────────────────────────────── */

func (h *Handler) verifyHook(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	challenge, err := h.svc.VerifyHook(r.Context(), r.PathValue("token"), q.Get("hub.mode"), q.Get("hub.verify_token"), q.Get("hub.challenge"))
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return httpx.ErrForbidden
		}
		return errHookMissing
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(challenge))
	return nil
}

func (h *Handler) waState(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	st, err := h.svc.WhatsAppState(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "state", st, err)
}

func (h *Handler) waConnect(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	st, err := h.svc.ConnectWhatsApp(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "state", st, err)
}

func (h *Handler) waLogout(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := h.svc.LogoutWhatsApp(r.Context(), actor(r), id); err != nil {
		return mapErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) waTest(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in struct {
		Phone string `json:"phone"`
		Text  string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	d, err := h.svc.TestWhatsApp(r.Context(), actor(r), id, in.Phone, in.Text)
	return write(w, http.StatusOK, "delivery", d, err)
}

func (h *Handler) conversation(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	c, err := h.svc.Conversation(r.Context(), actor(r), id)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, c)
	return nil
}

func (h *Handler) sendMessage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	m, err := h.svc.SendMessage(r.Context(), actor(r), id, in.Text)
	return write(w, http.StatusCreated, "message", m, err)
}

func listFilter(r *http.Request) (ListFilter, error) {
	q := r.URL.Query()
	f := ListFilter{Query: q.Get("q"), OwnerID: q.Get("ownerId"), OrganizationID: q.Get("organizationId")}
	if (f.OwnerID != "" && !IsID(f.OwnerID)) || (f.OrganizationID != "" && !IsID(f.OrganizationID)) {
		return f, httpx.ErrBadRequest
	}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	f.Offset, _ = strconv.Atoi(q.Get("offset"))
	return f, nil
}
