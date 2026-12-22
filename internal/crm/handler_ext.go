package crm

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

var (
	errInUse   = httpx.NewError(http.StatusConflict, "in_use", "Ainda há negociações aqui. Mova-as para outro lugar antes de excluir.")
	errLastOne = httpx.NewError(http.StatusConflict, "last_one", "É preciso ter ao menos um. Crie outro antes de excluir este.")
)

func (h *Handler) extRoutes(handle func(string, httpx.HandlerFunc)) {
	// Tarefas
	handle("GET /api/crm/tasks", h.tasks)
	handle("GET /api/crm/tasks/summary", h.taskSummary)
	handle("POST /api/crm/tasks", h.createTask)
	handle("PATCH /api/crm/tasks/{id}", h.updateTask)
	handle("DELETE /api/crm/tasks/{id}", h.trash(h.svc.SetTaskDeleted, true))
	handle("POST /api/crm/tasks/{id}/restore", h.trash(h.svc.SetTaskDeleted, false))

	// Produtos
	handle("GET /api/crm/products", h.products)
	handle("POST /api/crm/products", h.createProduct)
	handle("PATCH /api/crm/products/{id}", h.updateProduct)
	handle("DELETE /api/crm/products/{id}", h.deleteProduct)
	handle("GET /api/crm/deals/{id}/items", h.dealItems)
	handle("PUT /api/crm/deals/{id}/items", h.setDealItems)

	// Configurações
	handle("POST /api/crm/pipelines", h.createPipeline)
	handle("PATCH /api/crm/pipelines/{id}", h.renamePipeline)
	handle("DELETE /api/crm/pipelines/{id}", h.deletePipeline)
	handle("POST /api/crm/pipelines/{id}/stages", h.createStage)
	handle("PATCH /api/crm/stages/{id}", h.renameStage)
	handle("DELETE /api/crm/stages/{id}", h.deleteStage)
	handle("PUT /api/crm/order/{what}", h.reorder)
	handle("POST /api/crm/lists/{list}", h.addListItem)
	handle("PATCH /api/crm/lists/{list}/{id}", h.renameListItem)
	handle("DELETE /api/crm/lists/{list}/{id}", h.archiveListItem)
	handle("GET /api/crm/fields", h.fields)
	handle("POST /api/crm/fields", h.createField)
	handle("PATCH /api/crm/fields/{id}", h.updateField)
	handle("DELETE /api/crm/fields/{id}", h.deleteField)

	// Anotações, e-mail, relatórios, exportação
	handle("PATCH /api/crm/notes/{id}", h.editNote)
	handle("DELETE /api/crm/notes/{id}", h.deleteNote)
	handle("POST /api/crm/contacts/{id}/email", h.sendEmail)
	handle("GET /api/crm/reports", h.report)
	handle("GET /api/crm/export/{entity}", h.export)

	handle("GET /api/crm/trash", h.trashList)

	// Google Agenda de cada pessoa
	handle("GET /api/crm/google", h.googleStatus)
	handle("POST /api/crm/google", h.googleConnect)
	handle("DELETE /api/crm/google", h.googleDisconnect)

	// Conectores
	handle("POST /api/crm/integrations/{id}/sync", h.syncSheet)
	handle("GET /api/crm/integrations/{id}/site-stats", h.siteStats)
}

func noContent(w http.ResponseWriter, err error) error {
	if err != nil {
		return mapErr(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

/* ── Tarefas ────────────────────────────────────────────────────────────── */

func (h *Handler) tasks(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := TaskFilter{OwnerID: q.Get("ownerId"), DealID: q.Get("dealId"), ContactID: q.Get("contactId"), OrganizationID: q.Get("organizationId"), When: q.Get("when")}
	for _, id := range []string{f.OwnerID, f.DealID, f.ContactID, f.OrganizationID} {
		if id != "" && !IsID(id) {
			return httpx.ErrBadRequest
		}
	}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	list, err := h.svc.Tasks(r.Context(), actor(r), f)
	return write(w, http.StatusOK, "tasks", list, err)
}

func (h *Handler) taskSummary(w http.ResponseWriter, r *http.Request) error {
	owner := r.URL.Query().Get("ownerId")
	if owner != "" && !IsID(owner) {
		return httpx.ErrBadRequest
	}
	sum, err := h.svc.TaskSummary(r.Context(), actor(r), owner)
	return write(w, http.StatusOK, "summary", sum, err)
}

func (h *Handler) createTask(w http.ResponseWriter, r *http.Request) error {
	var in TaskFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	t, err := h.svc.CreateTask(r.Context(), actor(r), in)
	return write(w, http.StatusCreated, "task", t, err)
}

func (h *Handler) updateTask(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in TaskFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	t, err := h.svc.UpdateTask(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "task", t, err)
}

/* ── Produtos ───────────────────────────────────────────────────────────── */

func (h *Handler) products(w http.ResponseWriter, r *http.Request) error {
	list, err := h.svc.Products(r.Context(), actor(r), r.URL.Query().Get("q"), r.URL.Query().Get("active") == "1")
	return write(w, http.StatusOK, "products", list, err)
}

func (h *Handler) createProduct(w http.ResponseWriter, r *http.Request) error {
	var in ProductFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.CreateProduct(r.Context(), actor(r), in)
	return write(w, http.StatusCreated, "product", p, err)
}

func (h *Handler) updateProduct(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in ProductFields
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.UpdateProduct(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "product", p, err)
}

func (h *Handler) deleteProduct(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return noContent(w, h.svc.DeleteProduct(r.Context(), actor(r), id))
}

func (h *Handler) dealItems(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	items, err := h.svc.DealItems(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "items", items, err)
}

func (h *Handler) setDealItems(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in struct {
		Items []DealItem `json:"items"`
	}
	if err := decodeLarge(w, r, &in, 256<<10); err != nil {
		return err
	}
	items, deal, err := h.svc.SetDealItems(r.Context(), actor(r), id, in.Items)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "deal": deal})
	return nil
}

/* ── Configurações ──────────────────────────────────────────────────────── */

type nameIn struct {
	Name string `json:"name"`
}

func (h *Handler) createPipeline(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name   string   `json:"name"`
		Stages []string `json:"stages"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.CreatePipeline(r.Context(), actor(r), in.Name, in.Stages)
	return write(w, http.StatusCreated, "pipeline", p, err)
}

func (h *Handler) renamePipeline(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in nameIn
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.RenamePipeline(r.Context(), actor(r), id, in.Name)
	return write(w, http.StatusOK, "pipeline", p, err)
}

func (h *Handler) deletePipeline(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return noContent(w, h.svc.DeletePipeline(r.Context(), actor(r), id))
}

func (h *Handler) createStage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in nameIn
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	p, err := h.svc.CreateStage(r.Context(), actor(r), id, in.Name)
	return write(w, http.StatusCreated, "pipeline", p, err)
}

func (h *Handler) renameStage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in nameIn
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	return noContent(w, h.svc.RenameStage(r.Context(), actor(r), id, in.Name))
}

func (h *Handler) deleteStage(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return noContent(w, h.svc.DeleteStage(r.Context(), actor(r), id, r.URL.Query().Get("moveTo")))
}

func (h *Handler) reorder(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		IDs        []string `json:"ids"`
		PipelineID string   `json:"pipelineId"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	return noContent(w, h.svc.Reorder(r.Context(), actor(r), r.PathValue("what"), in.PipelineID, in.IDs))
}

func (h *Handler) addListItem(w http.ResponseWriter, r *http.Request) error {
	var in nameIn
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	item, err := h.svc.AddListItem(r.Context(), actor(r), r.PathValue("list"), in.Name)
	return write(w, http.StatusCreated, "item", item, err)
}

func (h *Handler) renameListItem(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in nameIn
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	return noContent(w, h.svc.RenameListItem(r.Context(), actor(r), r.PathValue("list"), id, in.Name))
}

func (h *Handler) archiveListItem(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return noContent(w, h.svc.ArchiveListItem(r.Context(), actor(r), r.PathValue("list"), id))
}

func (h *Handler) fields(w http.ResponseWriter, r *http.Request) error {
	list, err := h.svc.CustomFields(r.Context(), actor(r))
	return write(w, http.StatusOK, "fields", list, err)
}

func (h *Handler) createField(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Entity  string   `json:"entity"`
		Label   string   `json:"label"`
		Type    string   `json:"type"`
		Options []string `json:"options"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	f, err := h.svc.CreateCustomField(r.Context(), actor(r), CustomField{Entity: in.Entity, Label: in.Label, Type: in.Type, Options: in.Options})
	return write(w, http.StatusCreated, "field", f, err)
}

func (h *Handler) updateField(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in CustomFieldChange
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	f, err := h.svc.UpdateCustomField(r.Context(), actor(r), id, in)
	return write(w, http.StatusOK, "field", f, err)
}

func (h *Handler) deleteField(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return noContent(w, h.svc.DeleteCustomField(r.Context(), actor(r), id))
}

/* ── Anotações, e-mail, relatórios, exportação ──────────────────────────── */

func (h *Handler) editNote(w http.ResponseWriter, r *http.Request) error {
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
	return noContent(w, h.svc.EditNote(r.Context(), actor(r), id, in.Body, false))
}

func (h *Handler) deleteNote(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	return noContent(w, h.svc.EditNote(r.Context(), actor(r), id, "", true))
}

func (h *Handler) sendEmail(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var in struct {
		Subject string `json:"subject"`
		Body    string `json:"body"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	m, err := h.svc.SendEmail(r.Context(), actor(r), id, in.Subject, in.Body)
	return write(w, http.StatusCreated, "message", m, err)
}

func (h *Handler) report(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := ReportFilter{PipelineID: q.Get("pipelineId"), OwnerID: q.Get("ownerId")}
	for _, id := range []string{f.PipelineID, f.OwnerID} {
		if id != "" && !IsID(id) {
			return httpx.ErrBadRequest
		}
	}
	if v := q.Get("from"); v != "" {
		t, err := time.ParseInLocation(time.DateOnly, v, brt)
		if err != nil {
			return httpx.ErrBadRequest
		}
		f.From = t
	}
	if v := q.Get("to"); v != "" {
		t, err := time.ParseInLocation(time.DateOnly, v, brt)
		if err != nil {
			return httpx.ErrBadRequest
		}
		f.To = t.Add(24 * time.Hour) // inclusive
	}
	rep, err := h.svc.Report(r.Context(), actor(r), f)
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusOK, rep)
	return nil
}

func (h *Handler) export(w http.ResponseWriter, r *http.Request) error {
	entity := r.PathValue("entity")
	label := map[string]string{"deals": "negociacoes", "contacts": "contatos", "organizations": "empresas"}[entity]
	if label == "" {
		return httpx.ErrNotFound
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="gapcore-`+label+`-`+time.Now().In(brt).Format("2006-01-02")+`.csv"`)
	if err := h.svc.Export(r.Context(), actor(r), entity, w); err != nil {
		h.log.Error("export failed", "err", err)
	}
	return nil
}

/* ── Conectores ─────────────────────────────────────────────────────────── */

func (h *Handler) syncSheet(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	res, err := h.svc.SyncSheetNow(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "sync", res, err)
}

func (h *Handler) siteStats(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	st, err := h.svc.SiteStats(r.Context(), actor(r), id)
	return write(w, http.StatusOK, "stats", st, err)
}

// calendar serves the .ics feed; the secret in the link is the credential.
func (h *Handler) calendar(w http.ResponseWriter, r *http.Request) error {
	feed, err := h.svc.CalendarFeed(r.Context(), strings.TrimSuffix(r.PathValue("token"), ".ics"))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return errHookMissing
		}
		return err
	}
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=300")
	_, _ = w.Write([]byte(feed))
	return nil
}

func (h *Handler) trashList(w http.ResponseWriter, r *http.Request) error {
	list, err := h.svc.Trash(r.Context(), actor(r))
	return write(w, http.StatusOK, "items", list, err)
}

/* ── Google Agenda ──────────────────────────────────────────────────────── */

var (
	errGoogleOff       = httpx.NewError(http.StatusServiceUnavailable, "google_off", "O Google Agenda não está configurado no servidor.")
	errGoogleRejected  = httpx.NewError(http.StatusBadRequest, "google_rejected", "O Google não autorizou. Tente conectar de novo.")
	errGoogleNoScope   = httpx.NewError(http.StatusBadRequest, "google_no_scope", "Faltou permitir o acesso à agenda. Conecte de novo e deixe marcada a opção do Google Agenda.")
	errGoogleNoRefresh = httpx.NewError(http.StatusBadRequest, "google_no_refresh", "O Google não liberou o acesso contínuo. Remova o GapCore em myaccount.google.com/permissions e conecte de novo.")
)

func (h *Handler) googleStatus(w http.ResponseWriter, r *http.Request) error {
	st, err := h.svc.GoogleStatus(r.Context(), actor(r))
	return write(w, http.StatusOK, "google", st, err)
}

func (h *Handler) googleConnect(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Code string `json:"code"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	st, err := h.svc.ConnectGoogle(r.Context(), actor(r), in.Code)
	switch {
	case errors.Is(err, ErrGoogleOff):
		return errGoogleOff
	case errors.Is(err, ErrGoogleRejected):
		return errGoogleRejected
	case errors.Is(err, ErrGoogleNoScope):
		return errGoogleNoScope
	case errors.Is(err, ErrGoogleNoRefresh):
		return errGoogleNoRefresh
	}
	return write(w, http.StatusOK, "google", st, err)
}

func (h *Handler) googleDisconnect(w http.ResponseWriter, r *http.Request) error {
	return noContent(w, h.svc.DisconnectGoogle(r.Context(), actor(r)))
}
