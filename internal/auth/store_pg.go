package auth

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore implements Store on PostgreSQL. Plain SQL with parameters — no ORM.
type PgStore struct{ db *pgxpool.Pool }

func NewPgStore(db *pgxpool.Pool) *PgStore { return &PgStore{db: db} }

// userCols reads a user joined with its company (alias c). A disabled company
// makes every member read as disabled, which locks them out everywhere.
const userCols = `u.id::text, u.company_id::text, u.role, u.email::text, u.name, coalesce(u.password_hash, ''),
	coalesce(u.google_sub, ''), coalesce(u.picture_url, ''),
	CASE WHEN c.status = 'active' THEN u.status ELSE 'disabled' END, u.created_at, u.last_login_at`

const userFrom = ` FROM users u JOIN companies c ON c.id = u.company_id `

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.CompanyID, &u.Role, &u.Email, &u.Name, &u.PasswordHash, &u.GoogleSub, &u.PictureURL,
		&u.Status, &u.CreatedAt, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

func (s *PgStore) UserByEmail(ctx context.Context, email string) (User, error) {
	return scanUser(s.db.QueryRow(ctx, `SELECT `+userCols+userFrom+`WHERE u.email = $1`, email))
}

func (s *PgStore) UserByID(ctx context.Context, id string) (User, error) {
	return scanUser(s.db.QueryRow(ctx, `SELECT `+userCols+userFrom+`WHERE u.id = $1`, id))
}

func (s *PgStore) UserByGoogleSub(ctx context.Context, sub string) (User, error) {
	return scanUser(s.db.QueryRow(ctx, `SELECT `+userCols+userFrom+`WHERE u.google_sub = $1`, sub))
}

func nullable(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func (s *PgStore) CreateUser(ctx context.Context, u User) (User, error) {
	return createUser(ctx, s.db, u)
}

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// createUser inserts, then reads the user back with its company (a CTE could
// not: the outer SELECT would not see the row the INSERT just wrote).
func createUser(ctx context.Context, q queryer, u User) (User, error) {
	var id string
	err := q.QueryRow(ctx, `
		INSERT INTO users (company_id, role, email, name, password_hash, google_sub, picture_url)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id::text`,
		u.CompanyID, string(u.Role), u.Email, u.Name, nullable(u.PasswordHash), nullable(u.GoogleSub), nullable(u.PictureURL),
	).Scan(&id)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" && pgErr.ConstraintName == "users_email_key" {
		return User{}, ErrEmailTaken
	}
	if err != nil {
		return User{}, err
	}
	return scanUser(q.QueryRow(ctx, `SELECT `+userCols+userFrom+`WHERE u.id = $1`, id))
}

func (s *PgStore) LinkGoogle(ctx context.Context, userID string, p GoogleProfile) (User, error) {
	if _, err := s.db.Exec(ctx, `
		UPDATE users
		SET google_sub = $2, picture_url = coalesce($3, picture_url), updated_at = now()
		WHERE id = $1`,
		userID, p.Sub, nullable(p.Picture)); err != nil {
		return User{}, err
	}
	return s.UserByID(ctx, userID)
}

func (s *PgStore) TouchLogin(ctx context.Context, userID string) error {
	_, err := s.db.Exec(ctx, `UPDATE users SET last_login_at = now() WHERE id = $1`, userID)
	return err
}

func (s *PgStore) CreateSession(ctx context.Context, n NewSession) (Session, error) {
	var ip *netip.Addr
	if a, err := netip.ParseAddr(n.IP); err == nil {
		ip = &a
	}
	var out Session
	err := s.db.QueryRow(ctx, `
		INSERT INTO sessions (token_hash, user_id, method, persistent, expires_at, ip, user_agent)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id::text, user_id::text, method, persistent, expires_at, last_seen_at`,
		n.TokenHash, n.UserID, string(n.Method), n.Persistent, n.ExpiresAt, ip, nullable(truncate(n.UserAgent, 300)),
	).Scan(&out.ID, &out.UserID, &out.Method, &out.Persistent, &out.ExpiresAt, &out.LastSeenAt)
	return out, err
}

func (s *PgStore) SessionByTokenHash(ctx context.Context, hash []byte) (Session, error) {
	var out Session
	err := s.db.QueryRow(ctx, `
		SELECT id::text, user_id::text, method, persistent, expires_at, last_seen_at
		FROM sessions WHERE token_hash = $1 AND expires_at > now()`, hash,
	).Scan(&out.ID, &out.UserID, &out.Method, &out.Persistent, &out.ExpiresAt, &out.LastSeenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return out, err
}

func (s *PgStore) ExtendSession(ctx context.Context, id string, expiresAt time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE sessions SET expires_at = $2, last_seen_at = now() WHERE id = $1`, id, expiresAt)
	return err
}

func (s *PgStore) DeleteSessionByTokenHash(ctx context.Context, hash []byte) error {
	_, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, hash)
	return err
}

func (s *PgStore) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now()`)
	if err != nil {
		return 0, err
	}
	// Spent or expired password links go with them.
	_, err = s.db.Exec(ctx, `DELETE FROM password_resets WHERE expires_at <= now() - interval '1 day'`)
	return tag.RowsAffected(), err
}

func (s *PgStore) CompanyByID(ctx context.Context, id string) (Company, error) {
	var c Company
	err := s.db.QueryRow(ctx, `SELECT id::text, name, slug, status FROM companies WHERE id = $1`, id).
		Scan(&c.ID, &c.Name, &c.Slug, &c.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Company{}, ErrNotFound
	}
	return c, err
}

func (s *PgStore) ModulesFor(ctx context.Context, companyID string, role Role) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT module FROM company_modules
		WHERE company_id = $1 AND $2 = ANY (roles)
		ORDER BY module`, companyID, string(role))
	if err != nil {
		return nil, err
	}
	mods, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if mods == nil {
		mods = []string{}
	}
	return mods, err
}

const inviteCols = `i.id::text, i.company_id::text, c.name, i.email::text, i.role, i.expires_at`

const openInvite = ` FROM invitations i JOIN companies c ON c.id = i.company_id
	WHERE i.accepted_at IS NULL AND i.expires_at > now() AND c.status = 'active' `

func scanInvite(row pgx.Row) (Invite, error) {
	var i Invite
	err := row.Scan(&i.ID, &i.CompanyID, &i.CompanyName, &i.Email, &i.Role, &i.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Invite{}, ErrNotFound
	}
	return i, err
}

func (s *PgStore) InviteByTokenHash(ctx context.Context, hash []byte) (Invite, error) {
	return scanInvite(s.db.QueryRow(ctx, `SELECT `+inviteCols+openInvite+`AND i.token_hash = $1`, hash))
}

func (s *PgStore) InviteByEmail(ctx context.Context, email string) (Invite, error) {
	return scanInvite(s.db.QueryRow(ctx, `SELECT `+inviteCols+openInvite+`AND i.email = $1
		ORDER BY i.created_at DESC LIMIT 1`, email))
}

func (s *PgStore) AcceptInvite(ctx context.Context, inviteID string, u User) (User, error) {
	var out User
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE invitations SET accepted_at = now()
			WHERE id = $1 AND accepted_at IS NULL AND expires_at > now()`, inviteID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrInviteInvalid // accepted or expired meanwhile
		}
		out, err = createUser(ctx, tx, u)
		return err
	})
	return out, err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

/* ── Company administration (admin CLI) ───────────────────────────────── */

func (s *PgStore) CompanyBySlug(ctx context.Context, slug string) (Company, error) {
	var c Company
	err := s.db.QueryRow(ctx, `SELECT id::text, name, slug, status FROM companies WHERE slug = $1`, slug).
		Scan(&c.ID, &c.Name, &c.Slug, &c.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Company{}, ErrNotFound
	}
	return c, err
}

// SoleCompany returns the company when exactly one exists (CLI default).
func (s *PgStore) SoleCompany(ctx context.Context) (Company, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text, name, slug, status FROM companies LIMIT 2`)
	if err != nil {
		return Company{}, err
	}
	cs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Company, error) {
		var c Company
		return c, r.Scan(&c.ID, &c.Name, &c.Slug, &c.Status)
	})
	if err != nil {
		return Company{}, err
	}
	if len(cs) != 1 {
		return Company{}, ErrNotFound
	}
	return cs[0], nil
}

func (s *PgStore) CreateCompany(ctx context.Context, name, slug string, modules []string) (Company, error) {
	var c Company
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `INSERT INTO companies (name, slug) VALUES ($1, $2)
			RETURNING id::text, name, slug, status`, name, slug).Scan(&c.ID, &c.Name, &c.Slug, &c.Status); err != nil {
			return err
		}
		return setModules(ctx, tx, c.ID, modules)
	})
	return c, err
}

// SetCompanyModules makes the company have exactly these modules. Modules it
// keeps preserve their role settings.
func (s *PgStore) SetCompanyModules(ctx context.Context, companyID string, modules []string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return setModules(ctx, tx, companyID, modules) })
}

func setModules(ctx context.Context, tx pgx.Tx, companyID string, modules []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM company_modules WHERE company_id = $1 AND NOT (module = ANY ($2))`, companyID, modules); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO company_modules (company_id, module)
		SELECT $1, unnest($2::text[]) ON CONFLICT DO NOTHING`, companyID, modules)
	return err
}
