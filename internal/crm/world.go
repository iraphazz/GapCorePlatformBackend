package crm

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

// GapCore World hands businesses found on the map to the CRM. They go through
// Intake like any other source, so an existing client is reused and only empty
// fields are filled. The OSM id is kept as an external ref: adding the same
// business twice opens the first one instead of creating anything.

const (
	worldProvider = "world"
	worldSource   = "GapCore World"
)

// WorldBusiness is a business picked on the map.
type WorldBusiness struct {
	ID      string `json:"id"` // OSM id, like "node/123"
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Phone   string `json:"phone"`
	Website string `json:"website"`
	Address string `json:"address"`
	City    string `json:"city"`
	State   string `json:"state"`
}

// WorldAdded links a business to its company in the CRM.
type WorldAdded struct {
	BusinessID     string `json:"businessId"`
	OrganizationID string `json:"organizationId"`
	DealID         string `json:"dealId,omitempty"`
	// Already is true when it was in the CRM before this request.
	Already bool `json:"already"`
}

// firstPhone: OSM keeps several numbers in one field ("a; b").
func firstPhone(s string) string {
	p, _, _ := strings.Cut(strings.ReplaceAll(s, ",", ";"), ";")
	return strings.TrimSpace(p)
}

// AddWorldBusiness creates the company and a negotiation for a business.
func (s *Service) AddWorldBusiness(ctx context.Context, u auth.User, b WorldBusiness) (WorldAdded, error) {
	b.ID, b.Name = strings.TrimSpace(b.ID), collapse(b.Name)
	if b.ID == "" || len(b.ID) > 200 {
		return WorldAdded{}, &FieldError{"id", "Comércio inválido. Atualize a página e tente de novo."}
	}
	if b.Name == "" {
		return WorldAdded{}, &FieldError{"name", "Esse comércio não tem nome."}
	}
	out := WorldAdded{BusinessID: b.ID}
	if s.pg == nil {
		return out, errors.New("crm: world needs the postgres store")
	}
	org, deal, err := s.pg.worldRef(ctx, u.CompanyID, b.ID)
	if err != nil {
		return out, err
	}
	if org != "" {
		out.OrganizationID, out.DealID, out.Already = org, deal, true
		return out, nil
	}

	if err := s.store.EnsureDefaults(ctx, u.CompanyID); err != nil {
		return out, err
	}
	source, err := s.pg.worldSourceID(ctx, u.CompanyID)
	if err != nil {
		return out, err
	}
	phone := firstPhone(b.Phone)
	res, err := s.Intake(ctx, u.CompanyID, IntakeOptions{
		Provider: worldProvider, SourceName: worldSource, CreateDeal: true, SourceID: source, OwnerID: u.ID,
	}, Record{Company: b.Name, Title: b.Name, Phone: phone, ExternalID: b.ID})
	if err != nil {
		return out, err
	}
	out.OrganizationID, out.DealID = res.OrganizationID, res.DealID

	// The rest of the card; whatever OSM has that the CRM can't take is skipped.
	f := OrganizationFields{}
	for _, v := range []struct {
		dst **string
		val string
	}{{&f.Phone, phone}, {&f.Website, b.Website}, {&f.Segment, b.Kind}, {&f.Address, b.Address}, {&f.City, b.City}, {&f.State, b.State}} {
		if val := strings.TrimSpace(v.val); val != "" {
			*v.dst = &val
		}
	}
	if normalizeOrganization(&f, false) != nil {
		f = OrganizationFields{Segment: f.Segment, City: f.City}
	}
	if _, err := s.pg.FillOrganization(ctx, u.CompanyID, Actor{Name: worldSource, Integration: worldSource}, res.OrganizationID, f); err != nil {
		s.log.WarnContext(ctx, "world: filling company", "err", err)
	}
	return out, s.pg.saveWorldRef(ctx, u.CompanyID, b.ID, res.OrganizationID)
}

// WorldAddedList tells which businesses this company already took to the CRM.
func (s *Service) WorldAddedList(ctx context.Context, u auth.User) ([]WorldAdded, error) {
	if s.pg == nil {
		return nil, nil
	}
	return s.pg.worldRefs(ctx, u.CompanyID)
}

// Companies in the trash don't count: the business can be added again.
const worldRefsSQL = `
	SELECT x.external_id, x.entity_id::text, coalesce((
		SELECT d.id::text FROM crm_deals d
		WHERE d.organization_id = o.id AND d.deleted_at IS NULL ORDER BY d.created_at DESC LIMIT 1), '')
	FROM crm_external_refs x
	JOIN crm_organizations o ON o.id = x.entity_id AND o.deleted_at IS NULL
	WHERE x.company_id = $1 AND x.provider = 'world' AND x.entity_type = 'organization'`

func (p *PgStore) worldRef(ctx context.Context, companyID, id string) (org, deal string, err error) {
	var ext string
	err = p.db.QueryRow(ctx, worldRefsSQL+` AND x.external_id = $2`, companyID, id).Scan(&ext, &org, &deal)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return org, deal, err
}

func (p *PgStore) worldRefs(ctx context.Context, companyID string) ([]WorldAdded, error) {
	rows, err := p.db.Query(ctx, worldRefsSQL, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (WorldAdded, error) {
		a := WorldAdded{Already: true}
		return a, r.Scan(&a.BusinessID, &a.OrganizationID, &a.DealID)
	})
}

func (p *PgStore) saveWorldRef(ctx context.Context, companyID, id, orgID string) error {
	_, err := p.db.Exec(ctx, `INSERT INTO crm_external_refs (company_id, provider, entity_type, external_id, entity_id)
		VALUES ($1, 'world', 'organization', $2, $3)
		ON CONFLICT (company_id, provider, entity_type, external_id) DO UPDATE SET entity_id = EXCLUDED.entity_id`, companyID, id, orgID)
	return err
}

// worldSourceID finds the "GapCore World" source, creating it the first time.
func (p *PgStore) worldSourceID(ctx context.Context, companyID string) (string, error) {
	var id string
	err := p.db.QueryRow(ctx, `SELECT id::text FROM crm_sources WHERE company_id = $1 AND name = $2 ORDER BY archived_at NULLS FIRST LIMIT 1`, companyID, worldSource).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = p.db.QueryRow(ctx, `INSERT INTO crm_sources (company_id, name, position)
			SELECT $1, $2, coalesce(max(position), 0) + 1 FROM crm_sources WHERE company_id = $1 RETURNING id::text`, companyID, worldSource).Scan(&id)
	}
	return id, err
}

/* ── HTTP ───────────────────────────────────────────────────────────────── */

func (h *Handler) worldAdded(w http.ResponseWriter, r *http.Request) error {
	list, err := h.svc.WorldAddedList(r.Context(), actor(r))
	if list == nil {
		list = []WorldAdded{}
	}
	return write(w, http.StatusOK, "added", list, err)
}

func (h *Handler) worldAdd(w http.ResponseWriter, r *http.Request) error {
	var in WorldBusiness
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	out, err := h.svc.AddWorldBusiness(r.Context(), actor(r), in)
	return write(w, http.StatusOK, "added", out, err)
}
