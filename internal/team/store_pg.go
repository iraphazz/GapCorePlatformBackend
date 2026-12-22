package team

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

type PgStore struct{ db *pgxpool.Pool }

func NewPgStore(db *pgxpool.Pool) *PgStore { return &PgStore{db: db} }

func (s *PgStore) CompanyName(ctx context.Context, companyID string) (string, error) {
	var name string
	err := s.db.QueryRow(ctx, `SELECT name FROM companies WHERE id = $1`, companyID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

const memberCols = `id::text, email::text, name, coalesce(picture_url, ''), role, status, created_at, last_login_at`

func scanMember(row pgx.Row) (Member, error) {
	var m Member
	err := row.Scan(&m.ID, &m.Email, &m.Name, &m.PictureURL, &m.Role, &m.Status, &m.CreatedAt, &m.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	return m, err
}

func (s *PgStore) Members(ctx context.Context, companyID string) ([]Member, error) {
	rows, err := s.db.Query(ctx, `SELECT `+memberCols+` FROM users WHERE company_id = $1
		ORDER BY status, CASE role WHEN 'admin' THEN 0 WHEN 'manager' THEN 1 ELSE 2 END, name`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Member, error) { return scanMember(r) })
}

func (s *PgStore) UpdateMember(ctx context.Context, companyID, id string, c MemberChange) (Member, error) {
	var role, status *string
	if c.Role != nil {
		r := string(*c.Role)
		role = &r
	}
	status = c.Status
	var m Member
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var err error
		m, err = scanMember(tx.QueryRow(ctx, `
			UPDATE users SET role = coalesce($3, role), status = coalesce($4, status), updated_at = now()
			WHERE company_id = $1 AND id = $2
			RETURNING `+memberCols, companyID, id, role, status))
		if err != nil {
			return err
		}
		if m.Status == "disabled" {
			_, err = tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, m.ID)
		}
		return err
	})
	return m, err
}

const invitationCols = `i.id::text, i.email::text, i.role, coalesce(u.name, ''), i.created_at, i.expires_at`

const invitationFrom = ` FROM invitations i LEFT JOIN users u ON u.id = i.invited_by `

func scanInvitation(row pgx.Row) (Invitation, error) {
	var i Invitation
	err := row.Scan(&i.ID, &i.Email, &i.Role, &i.InvitedByName, &i.CreatedAt, &i.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Invitation{}, ErrNotFound
	}
	return i, err
}

func (s *PgStore) Invitations(ctx context.Context, companyID string) ([]Invitation, error) {
	rows, err := s.db.Query(ctx, `SELECT `+invitationCols+invitationFrom+`
		WHERE i.company_id = $1 AND i.accepted_at IS NULL ORDER BY i.created_at DESC`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Invitation, error) { return scanInvitation(r) })
}

func (s *PgStore) byID(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (Invitation, error) {
	return scanInvitation(q.QueryRow(ctx, `SELECT `+invitationCols+invitationFrom+`WHERE i.id = $1`, id))
}

func (s *PgStore) UpsertInvitation(ctx context.Context, n NewInvitation) (Invitation, error) {
	var id string
	err := s.db.QueryRow(ctx, `
		INSERT INTO invitations (company_id, email, role, token_hash, invited_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (company_id, email) WHERE accepted_at IS NULL DO UPDATE
		SET role = EXCLUDED.role, token_hash = EXCLUDED.token_hash, invited_by = EXCLUDED.invited_by,
		    created_at = now(), expires_at = EXCLUDED.expires_at
		RETURNING id::text`,
		n.CompanyID, n.Email, string(n.Role), n.TokenHash, n.InvitedBy, n.ExpiresAt).Scan(&id)
	if err != nil {
		return Invitation{}, err
	}
	return s.byID(ctx, s.db, id)
}

func (s *PgStore) RotateInvitation(ctx context.Context, companyID, id string, hash []byte, expiresAt time.Time) (Invitation, error) {
	tag, err := s.db.Exec(ctx, `UPDATE invitations SET token_hash = $3, expires_at = $4
		WHERE company_id = $1 AND id = $2 AND accepted_at IS NULL`, companyID, id, hash, expiresAt)
	if err != nil {
		return Invitation{}, err
	}
	if tag.RowsAffected() == 0 {
		return Invitation{}, ErrNotFound
	}
	return s.byID(ctx, s.db, id)
}

func (s *PgStore) DeleteInvitation(ctx context.Context, companyID, id string) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM invitations WHERE company_id = $1 AND id = $2 AND accepted_at IS NULL`, companyID, id)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *PgStore) EmailHasAccount(ctx context.Context, email string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE email = $1)`, email).Scan(&ok)
	return ok, err
}

func scanModule(row pgx.Row) (ModuleAccess, error) {
	var m ModuleAccess
	var roles []string
	err := row.Scan(&m.Module, &roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModuleAccess{}, ErrNotFound
	}
	for _, r := range roles {
		m.Roles = append(m.Roles, auth.Role(r))
	}
	return m, err
}

func (s *PgStore) Modules(ctx context.Context, companyID string) ([]ModuleAccess, error) {
	rows, err := s.db.Query(ctx, `SELECT module, roles FROM company_modules WHERE company_id = $1 ORDER BY module`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ModuleAccess, error) { return scanModule(r) })
}

func (s *PgStore) SetModuleRoles(ctx context.Context, companyID, module string, roles []auth.Role) (ModuleAccess, error) {
	rs := make([]string, len(roles))
	for i, r := range roles {
		rs[i] = string(r)
	}
	m, err := scanModule(s.db.QueryRow(ctx, `UPDATE company_modules SET roles = $3
		WHERE company_id = $1 AND module = $2 RETURNING module, roles`, companyID, module, rs))
	if errors.Is(err, ErrNotFound) {
		return ModuleAccess{}, ErrInvalidModule
	}
	return m, err
}
