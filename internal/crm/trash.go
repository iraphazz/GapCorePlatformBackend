package crm

// Lixeira: deals, contacts and companies deleted in the last 30 days, to restore.

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

type TrashItem struct {
	Entity    string    `json:"entity"` // deals | contacts | organizations
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	DeletedAt time.Time `json:"deletedAt"`
}

func (s *PgStore) Trash(ctx context.Context, companyID, ownerID string) ([]TrashItem, error) {
	rows, err := s.db.Query(ctx, `
		SELECT * FROM (
			SELECT 'deals', id::text, title, deleted_at FROM crm_deals
			WHERE company_id = $1 AND deleted_at > now() - interval '30 days' AND ($2 = '' OR owner_id::text = $2)
			UNION ALL
			SELECT 'contacts', id::text, name, deleted_at FROM crm_contacts
			WHERE company_id = $1 AND deleted_at > now() - interval '30 days' AND $2 = ''
			UNION ALL
			SELECT 'organizations', id::text, name, deleted_at FROM crm_organizations
			WHERE company_id = $1 AND deleted_at > now() - interval '30 days' AND $2 = ''
		) t ORDER BY 4 DESC LIMIT 300`, companyID, ownerID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (TrashItem, error) {
		var t TrashItem
		return t, r.Scan(&t.Entity, &t.ID, &t.Name, &t.DeletedAt)
	})
}

// Trash: managers see everything deleted; sellers, their own negotiations.
func (s *Service) Trash(ctx context.Context, u auth.User) ([]TrashItem, error) {
	pg, err := s.pgStore()
	if err != nil {
		return nil, err
	}
	owner := ""
	if !seesAll(u) {
		owner = u.ID
	}
	return pg.Trash(ctx, u.CompanyID, owner)
}
