package crm

// Produtos e serviços: the company's catalog, and the items of each
// negotiation. When a negotiation has items, its value is their total.

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

type Product struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Code        string    `json:"code,omitempty"`
	Description string    `json:"description,omitempty"`
	PriceCents  int64     `json:"priceCents"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"createdAt"`
}

type ProductFields struct {
	Name        *string `json:"name"`
	Code        *string `json:"code"`
	Description *string `json:"description"`
	PriceCents  *int64  `json:"priceCents"`
	Active      *bool   `json:"active"`
}

type DealItem struct {
	ID             string  `json:"id,omitempty"`
	ProductID      string  `json:"productId,omitempty"`
	Name           string  `json:"name"`
	Quantity       float64 `json:"quantity"`
	UnitPriceCents int64   `json:"unitPriceCents"`
	DiscountCents  int64   `json:"discountCents"`
	TotalCents     int64   `json:"totalCents"`
}

func itemTotal(it DealItem) int64 {
	return max(int64(math.Round(it.Quantity*float64(it.UnitPriceCents)))-it.DiscountCents, 0)
}

/* ── Store ──────────────────────────────────────────────────────────────── */

const productSelect = `SELECT id::text, name, coalesce(code, ''), coalesce(description, ''), price_cents, active, created_at FROM crm_products`

func scanProduct(r pgx.Row) (Product, error) {
	var p Product
	err := r.Scan(&p.ID, &p.Name, &p.Code, &p.Description, &p.PriceCents, &p.Active, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (s *PgStore) Products(ctx context.Context, companyID, q string, activeOnly bool) ([]Product, error) {
	rows, err := s.db.Query(ctx, productSelect+` WHERE company_id = $1 AND deleted_at IS NULL AND (NOT $3 OR active)
		AND ($2 = '' OR crm_norm(name || ' ' || coalesce(code, '')) LIKE '%' || crm_norm($2) || '%')
		ORDER BY active DESC, name LIMIT 500`, companyID, likeEscape(q), activeOnly)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Product, error) { return scanProduct(r) })
}

func (s *PgStore) CreateProduct(ctx context.Context, companyID string, a Actor, f ProductFields) (Product, error) {
	var p Product
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		active := f.Active == nil || *f.Active
		var price int64
		if f.PriceCents != nil {
			price = *f.PriceCents
		}
		var err error
		p, err = scanProduct(tx.QueryRow(ctx, `INSERT INTO crm_products (company_id, name, code, description, price_cents, active)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text, name, coalesce(code, ''), coalesce(description, ''), price_cents, active, created_at`,
			companyID, str(f.Name), nz(f.Code), nz(f.Description), price, active))
		if err != nil {
			return err
		}
		return emit(ctx, tx, companyID, a, "product", p.ID, "product.created", map[string]any{"target": p.Name})
	})
	return p, err
}

func (s *PgStore) UpdateProduct(ctx context.Context, companyID string, a Actor, id string, f ProductFields) (Product, error) {
	var set setList
	if f.Name != nil {
		set.add("name", *f.Name)
	}
	if f.Code != nil {
		set.add("code", nz(f.Code))
	}
	if f.Description != nil {
		set.add("description", nz(f.Description))
	}
	if f.PriceCents != nil {
		set.add("price_cents", *f.PriceCents)
	}
	if f.Active != nil {
		set.add("active", *f.Active)
	}
	if len(set.sets) == 0 {
		return Product{}, ErrNothingChanged
	}
	set.sets = append(set.sets, "updated_at = now()")
	return scanProduct(s.db.QueryRow(ctx, `UPDATE crm_products SET `+strings.Join(set.sets, ", ")+
		` WHERE company_id = `+set.arg(companyID)+` AND id = `+set.arg(id)+` AND deleted_at IS NULL
		RETURNING id::text, name, coalesce(code, ''), coalesce(description, ''), price_cents, active, created_at`, set.args...))
}

func (s *PgStore) DeleteProduct(ctx context.Context, companyID, id string) error {
	tag, err := s.db.Exec(ctx, `UPDATE crm_products SET deleted_at = now(), active = false WHERE company_id = $1 AND id = $2 AND deleted_at IS NULL`, companyID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func dealItems(ctx context.Context, q querier, companyID, dealID string) ([]DealItem, error) {
	rows, err := q.Query(ctx, `SELECT id::text, coalesce(product_id::text, ''), name, quantity::float8, unit_price_cents, discount_cents
		FROM crm_deal_products WHERE company_id = $1 AND deal_id = $2 ORDER BY created_at, id`, companyID, dealID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (DealItem, error) {
		var it DealItem
		err := r.Scan(&it.ID, &it.ProductID, &it.Name, &it.Quantity, &it.UnitPriceCents, &it.DiscountCents)
		it.TotalCents = itemTotal(it)
		return it, err
	})
}

func (s *PgStore) DealItems(ctx context.Context, companyID, dealID string) ([]DealItem, error) {
	return dealItems(ctx, s.db, companyID, dealID)
}

// SetDealItems replaces the items of a deal; with items, the deal's value
// becomes their total.
func (s *PgStore) SetDealItems(ctx context.Context, companyID string, a Actor, dealID string, items []DealItem) ([]DealItem, Deal, error) {
	var out []DealItem
	var deal Deal
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		cur, err := scanDeal(tx.QueryRow(ctx, dealSelect+` WHERE d.company_id = $1 AND d.id = $2 AND d.deleted_at IS NULL FOR UPDATE OF d`, companyID, dealID))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM crm_deal_products WHERE deal_id = $1`, dealID); err != nil {
			return err
		}
		var total int64
		for _, it := range items {
			if it.ProductID != "" {
				var ok bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM crm_products WHERE id = $1 AND company_id = $2)`, it.ProductID, companyID).Scan(&ok); err != nil {
					return err
				}
				if !ok {
					return ErrInvalidRef
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO crm_deal_products (company_id, deal_id, product_id, name, quantity, unit_price_cents, discount_cents)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`, companyID, dealID, nz(&it.ProductID), it.Name, it.Quantity, it.UnitPriceCents, it.DiscountCents); err != nil {
				return err
			}
			total += itemTotal(it)
		}
		if len(items) > 0 && total != cur.ValueCents {
			if _, err := tx.Exec(ctx, `UPDATE crm_deals SET value_cents = $2, updated_at = now() WHERE id = $1`, dealID, total); err != nil {
				return err
			}
		}
		if err := emit(ctx, tx, companyID, a, "deal", dealID, "deal.updated", map[string]any{"target": cur.Title, "fields": []string{"products"}}); err != nil {
			return err
		}
		if out, err = dealItems(ctx, tx, companyID, dealID); err != nil {
			return err
		}
		deal, err = getDeal(ctx, tx, companyID, dealID)
		return err
	})
	return out, deal, err
}

/* ── Service ────────────────────────────────────────────────────────────── */

func normalizeProduct(f *ProductFields, creating bool) error {
	if err := name(&f.Name, creating, "name", "do produto"); err != nil {
		return err
	}
	if err := text(&f.Code, "code", 60); err != nil {
		return err
	}
	if err := text(&f.Description, "description", 2000); err != nil {
		return err
	}
	if f.PriceCents != nil && (*f.PriceCents < 0 || *f.PriceCents > 1e13) {
		return &FieldError{"priceCents", "Confira o preço."}
	}
	return nil
}

func (s *Service) Products(ctx context.Context, u auth.User, q string, activeOnly bool) ([]Product, error) {
	pg, err := s.pgStore()
	if err != nil {
		return nil, err
	}
	return pg.Products(ctx, u.CompanyID, strings.TrimSpace(q), activeOnly)
}

func (s *Service) CreateProduct(ctx context.Context, u auth.User, f ProductFields) (Product, error) {
	if err := canConfigure(u); err != nil {
		return Product{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return Product{}, err
	}
	if err := normalizeProduct(&f, true); err != nil {
		return Product{}, err
	}
	return pg.CreateProduct(ctx, u.CompanyID, actorOf(u), f)
}

func (s *Service) UpdateProduct(ctx context.Context, u auth.User, id string, f ProductFields) (Product, error) {
	if err := canConfigure(u); err != nil {
		return Product{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return Product{}, err
	}
	if err := normalizeProduct(&f, false); err != nil {
		return Product{}, err
	}
	return pg.UpdateProduct(ctx, u.CompanyID, actorOf(u), id, f)
}

func (s *Service) DeleteProduct(ctx context.Context, u auth.User, id string) error {
	if err := canConfigure(u); err != nil {
		return err
	}
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	return pg.DeleteProduct(ctx, u.CompanyID, id)
}

func (s *Service) DealItems(ctx context.Context, u auth.User, dealID string) ([]DealItem, error) {
	pg, err := s.pgStore()
	if err != nil {
		return nil, err
	}
	if _, err := s.deal(ctx, u, dealID); err != nil {
		return nil, err
	}
	return pg.DealItems(ctx, u.CompanyID, dealID)
}

func (s *Service) SetDealItems(ctx context.Context, u auth.User, dealID string, items []DealItem) ([]DealItem, Deal, error) {
	pg, err := s.pgStore()
	if err != nil {
		return nil, Deal{}, err
	}
	if _, err := s.deal(ctx, u, dealID); err != nil {
		return nil, Deal{}, err
	}
	if len(items) > 100 {
		return nil, Deal{}, &FieldError{"items", "Use até 100 itens."}
	}
	for i := range items {
		it := &items[i]
		it.Name = collapse(it.Name)
		if it.Name == "" {
			return nil, Deal{}, &FieldError{"items", "Dê um nome para cada item."}
		}
		if utf8.RuneCountInString(it.Name) > 160 {
			return nil, Deal{}, &FieldError{"items", "Nome do item longo demais."}
		}
		if it.ProductID != "" && !IsID(it.ProductID) {
			return nil, Deal{}, ErrInvalidRef
		}
		if it.Quantity <= 0 || it.Quantity > 1e9 || math.IsNaN(it.Quantity) {
			return nil, Deal{}, &FieldError{"items", "A quantidade precisa ser maior que zero."}
		}
		it.Quantity = math.Round(it.Quantity*1000) / 1000
		if it.UnitPriceCents < 0 || it.DiscountCents < 0 || it.UnitPriceCents > 1e13 {
			return nil, Deal{}, &FieldError{"items", "Confira os preços."}
		}
	}
	return pg.SetDealItems(ctx, u.CompanyID, actorOf(u), dealID, items)
}

// canConfigure: settings, catalog and custom fields are for admins and managers.
func canConfigure(u auth.User) error {
	if !seesAll(u) {
		return ErrForbidden
	}
	return nil
}
