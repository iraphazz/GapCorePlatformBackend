package crm

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/secret"
)

// Credentials are encrypted here, at the edge of the database: the rest of
// the CRM always sees plain values and never touches the key.
//   - crm_integrations.config: the keys in secretKeys (Meta token and app
//     secret, custom gateway headers);
//   - crm_integrations.signing_secret ("Avisar outro sistema");
//   - crm_google_accounts.refresh_token and access_token.

// WithSecrets turns on encryption of stored credentials.
func (s *PgStore) WithSecrets(b *secret.Box) *PgStore {
	s.box = b
	return s
}

// sealConfig returns a copy of c with its secrets encrypted.
func (s *PgStore) sealConfig(c map[string]any) map[string]any {
	if c == nil || s.box == nil {
		return c
	}
	out := make(map[string]any, len(c))
	for k, v := range c {
		out[k] = v
	}
	for _, k := range secretKeys {
		if v, ok := out[k].(string); ok {
			out[k] = s.box.Seal(v)
		}
	}
	return out
}

// scanIntegration reads a row and decrypts its secrets.
func (s *PgStore) scanIntegration(row pgx.Row) (Integration, error) {
	in, err := scanIntegration(row)
	if err != nil {
		return in, err
	}
	for _, k := range secretKeys {
		if v, ok := in.Config[k].(string); ok {
			if in.Config[k], err = s.box.Open(v); err != nil {
				return in, fmt.Errorf("integration %s: %w", in.ID, err)
			}
		}
	}
	if in.SigningSecret, err = s.box.Open(in.SigningSecret); err != nil {
		return in, fmt.Errorf("integration %s: %w", in.ID, err)
	}
	return in, nil
}

// SealStoredSecrets encrypts credentials saved before encryption existed (or
// while the server ran without SECRET_KEY). Safe to run on every start.
func (s *PgStore) SealStoredSecrets(ctx context.Context) (int, error) {
	return s.sealStored(ctx, "")
}

// sealStored does it for one company ("" = all).
func (s *PgStore) sealStored(ctx context.Context, companyID string) (int, error) {
	if s.box == nil {
		return 0, nil
	}
	type intRow struct {
		id      string
		config  map[string]any
		signing string
	}
	rows, err := s.db.Query(ctx, `SELECT id::text, config, coalesce(signing_secret, '') FROM crm_integrations WHERE $1 = '' OR company_id::text = $1`, companyID)
	if err != nil {
		return 0, err
	}
	ints, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (intRow, error) {
		var x intRow
		return x, r.Scan(&x.id, &x.config, &x.signing)
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, x := range ints {
		plain := x.signing != "" && !secret.IsSealed(x.signing)
		for _, k := range secretKeys {
			if v, ok := x.config[k].(string); ok && v != "" && !secret.IsSealed(v) {
				plain = true
			}
		}
		if !plain {
			continue
		}
		if _, err := s.db.Exec(ctx, `UPDATE crm_integrations SET config = $2, signing_secret = nullif($3, '') WHERE id = $1`,
			x.id, s.sealConfig(x.config), s.box.Seal(x.signing)); err != nil {
			return n, err
		}
		n++
	}

	type gRow struct{ user, refresh, access string }
	rows, err = s.db.Query(ctx, `SELECT user_id::text, refresh_token, coalesce(access_token, '') FROM crm_google_accounts WHERE $1 = '' OR company_id::text = $1`, companyID)
	if err != nil {
		return n, err
	}
	gs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (gRow, error) {
		var g gRow
		return g, r.Scan(&g.user, &g.refresh, &g.access)
	})
	if err != nil {
		return n, err
	}
	for _, g := range gs {
		if secret.IsSealed(g.refresh) && (g.access == "" || secret.IsSealed(g.access)) {
			continue
		}
		if _, err := s.db.Exec(ctx, `UPDATE crm_google_accounts SET refresh_token = $2, access_token = nullif($3, '') WHERE user_id = $1`,
			g.user, s.box.Seal(g.refresh), s.box.Seal(g.access)); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// SealStoredSecrets encrypts credentials still stored as plain text.
func (s *Service) SealStoredSecrets(ctx context.Context) (int, error) {
	if s.pg == nil {
		return 0, nil
	}
	return s.pg.SealStoredSecrets(ctx)
}
