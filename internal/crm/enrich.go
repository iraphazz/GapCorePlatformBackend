package crm

import (
	"context"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

// OrganizationEnricher is a source that fills an organization's data by
// itself (auto-preenchimento): the Receita Federal by CNPJ today; site
// metadata, WhatsApp profiles, other CRMs and spreadsheets plug in the same way.
//
// Rules every enricher gets for free from the store: it only writes fields
// that are still empty, never over what a person typed, and each field it
// fills is tagged with its id (filled_by) and shown in the record's history.
type OrganizationEnricher interface {
	ID() string   // stable id, e.g. "receita"
	Name() string // label shown to people, e.g. "Receita Federal"
	// Applies says whether the source has something to look up (e.g. a CNPJ).
	Applies(o Organization) bool
	Enrich(ctx context.Context, o Organization) (OrganizationFields, error)
}

// Receita fills organizations from the CNPJ registry (via BrasilAPI).
type Receita struct{ Lookup CNPJLookup }

func (Receita) ID() string                  { return "receita" }
func (Receita) Name() string                { return "Receita Federal" }
func (Receita) Applies(o Organization) bool { return ValidCNPJ(o.CNPJ) }
func (r Receita) Enrich(ctx context.Context, o Organization) (OrganizationFields, error) {
	info, err := r.Lookup.Lookup(ctx, o.CNPJ)
	if err != nil {
		return OrganizationFields{}, err
	}
	return OrganizationFields{
		LegalName: &info.LegalName, Email: &info.Email, Phone: &info.Phone, Segment: &info.Segment,
		Address: &info.Address, City: &info.City, State: &info.State,
	}, nil
}

// EnrichResult is what one run of auto-fill did.
type EnrichResult struct {
	Organization Organization        `json:"organization"`
	Filled       map[string][]string `json:"filled"` // source name → fields it filled
}

// EnrichOrganization runs every enricher that applies to the organization.
// A failing source is skipped; the others still run.
func (s *Service) EnrichOrganization(ctx context.Context, companyID, id string) (EnrichResult, error) {
	res := EnrichResult{Filled: map[string][]string{}}
	for _, e := range s.enrichers {
		o, err := s.store.Organization(ctx, companyID, id)
		if err != nil {
			return res, err
		}
		if !e.Applies(o) {
			continue
		}
		f, err := e.Enrich(ctx, o)
		if err != nil {
			s.log.WarnContext(ctx, "auto-fill source failed", "source", e.ID(), "err", err)
			continue
		}
		filled, err := s.store.FillOrganization(ctx, companyID, Actor{Name: e.Name(), Integration: e.ID()}, id, f)
		if err != nil {
			return res, err
		}
		if len(filled) > 0 {
			res.Filled[e.Name()] = filled
		}
	}
	o, err := s.store.Organization(ctx, companyID, id)
	res.Organization = o
	return res, err
}

// enrichLater fills the organization in the background, so saving never
// waits on an outside service.
func (s *Service) enrichLater(u auth.User, orgID string) {
	if orgID == "" || len(s.enrichers) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if !s.receitaOn(ctx, u.CompanyID) {
			return
		}
		if _, err := s.EnrichOrganization(ctx, u.CompanyID, orgID); err != nil {
			s.log.Warn("auto-fill failed", "organization", orgID, "err", err)
		}
	}()
}

// Enrich is the "Buscar dados" action: auto-fill now, for an organization the user sees.
func (s *Service) Enrich(ctx context.Context, u auth.User, id string) (EnrichResult, error) {
	if !s.receitaOn(ctx, u.CompanyID) {
		return EnrichResult{}, errReceitaOff
	}
	return s.EnrichOrganization(ctx, u.CompanyID, id)
}

// errReceitaOff: the company switched off the lookups in Integrações.
var errReceitaOff = &FieldError{"cnpj", "O preenchimento pela Receita Federal está desligado em Integrações."}
