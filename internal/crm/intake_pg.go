package crm

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// phoneCandidates: the same number with and without Brazil's country code and,
// for mobiles, the ninth digit (WhatsApp reports many numbers without it).
func phoneCandidates(d string) []string {
	n := d
	if len(d) >= 12 && strings.HasPrefix(d, "55") {
		n = d[2:]
	} else if len(d) > 11 {
		return []string{d}
	}
	national := []string{n}
	switch {
	case len(n) == 11 && n[2] == '9' && n[3] >= '6':
		national = append(national, n[:2]+n[3:])
	case len(n) == 10 && n[2] >= '6':
		national = append(national, n[:2]+"9"+n[2:])
	}
	c := []string{d}
	for _, v := range national {
		for _, p := range []string{v, "55" + v} {
			if p != d {
				c = append(c, p)
			}
		}
	}
	return c
}

func formatCNPJ(c string) string {
	if len(c) != 14 {
		return c
	}
	return c[:2] + "." + c[2:5] + "." + c[5:8] + "/" + c[8:12] + "-" + c[12:]
}

func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// Intake applies one cleaned record in a single transaction; see Service.Intake.
func (s *PgStore) Intake(ctx context.Context, companyID string, o IntakeOptions, r Record, value int64) (IntakeResult, error) {
	a := Actor{Name: o.SourceName, Integration: o.Provider}
	var res IntakeResult
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// One intake at a time per company, so two deliveries of the same lead
		// can't both create the client.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('crm_intake:' || $1))`, companyID); err != nil {
			return err
		}
		owner := o.OwnerID
		if owner != "" {
			if err := belongs(ctx, tx, "users", companyID, owner); err != nil {
				owner = ""
			}
		}

		/* 1. Empresa: by CNPJ, then by name. */
		orgID := ""
		if r.CNPJ != "" {
			err := tx.QueryRow(ctx, `SELECT id::text FROM crm_organizations WHERE company_id = $1 AND cnpj = $2 AND deleted_at IS NULL`, companyID, r.CNPJ).Scan(&orgID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if orgID == "" && r.Company != "" {
			err := tx.QueryRow(ctx, `SELECT id::text FROM crm_organizations WHERE company_id = $1 AND deleted_at IS NULL
				AND crm_norm(name) = crm_norm($2) ORDER BY created_at LIMIT 1`, companyID, r.Company).Scan(&orgID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if orgID != "" && r.CNPJ != "" {
				n, err := fillOrgCNPJ(ctx, tx, companyID, a, orgID, r.CNPJ)
				if err != nil {
					return err
				}
				res.Filled += n
			}
		}
		if orgID == "" && (r.Company != "" || r.CNPJ != "") {
			name := r.Company
			if name == "" {
				name = "CNPJ " + formatCNPJ(r.CNPJ)
			}
			id, err := insertOrganization(ctx, tx, companyID, a, OrganizationFields{Name: &name, CNPJ: optional(r.CNPJ), OwnerID: optional(owner)})
			if err != nil {
				return err
			}
			orgID, res.OrgCreated = id, true
		}
		res.OrganizationID = orgID

		/* 2. Contato: by external id, phone, e-mail. */
		contactID := ""
		if r.ExternalID != "" {
			err := tx.QueryRow(ctx, `SELECT x.entity_id::text FROM crm_external_refs x
				JOIN crm_contacts c ON c.id = x.entity_id AND c.deleted_at IS NULL
				WHERE x.company_id = $1 AND x.provider = $2 AND x.entity_type = 'contact' AND x.external_id = $3`,
				companyID, o.Provider, r.ExternalID).Scan(&contactID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if contactID == "" && r.Phone != "" {
			err := tx.QueryRow(ctx, `SELECT id::text FROM crm_contacts WHERE company_id = $1 AND deleted_at IS NULL
				AND phone = ANY($2) ORDER BY created_at LIMIT 1`, companyID, phoneCandidates(r.Phone)).Scan(&contactID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if contactID == "" && r.Email != "" {
			err := tx.QueryRow(ctx, `SELECT id::text FROM crm_contacts WHERE company_id = $1 AND deleted_at IS NULL
				AND email = $2 ORDER BY created_at LIMIT 1`, companyID, r.Email).Scan(&contactID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		// Only a company (no person data): don't create a contact named after it.
		hasPerson := r.Name != "" && !(r.Name == r.Company && r.Phone == "" && r.Email == "")
		if contactID == "" && hasPerson {
			id, err := insertContact(ctx, tx, companyID, a, ContactFields{
				Name: &r.Name, Phone: optional(r.Phone), Email: optional(r.Email), JobTitle: optional(r.JobTitle),
				OrganizationID: optional(orgID), OwnerID: optional(owner),
			})
			if err != nil {
				return err
			}
			// Everything on a contact created by a source came from that source.
			by := map[string]string{"name": o.SourceName}
			for k, v := range map[string]string{"phone": r.Phone, "email": r.Email, "jobTitle": r.JobTitle} {
				if v != "" {
					by[k] = o.SourceName
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE crm_contacts SET filled_by = $2 WHERE id = $1`, id, by); err != nil {
				return err
			}
			contactID, res.ContactCreated = id, true
		} else if contactID != "" {
			n, err := fillContact(ctx, tx, companyID, a, contactID, r, orgID)
			if err != nil {
				return err
			}
			res.Filled += n
		}
		res.ContactID = contactID
		if contactID != "" {
			_ = tx.QueryRow(ctx, `SELECT name FROM crm_contacts WHERE id = $1`, contactID).Scan(&res.ContactName)
		}
		if r.ExternalID != "" && contactID != "" && o.Provider != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO crm_external_refs (company_id, provider, entity_type, external_id, entity_id)
				VALUES ($1, $2, 'contact', $3, $4)
				ON CONFLICT (company_id, provider, entity_type, external_id) DO UPDATE SET entity_id = EXCLUDED.entity_id`,
				companyID, o.Provider, r.ExternalID, contactID); err != nil {
				return err
			}
		}

		/* 3. Negociação: one open per client and source in 24 h (re-sent forms don't duplicate). */
		dealID := ""
		if o.CreateDeal && (contactID != "" || orgID != "") {
			err := tx.QueryRow(ctx, `
				SELECT d.id::text FROM crm_deals d
				WHERE d.company_id = $1 AND d.status = 'open' AND d.deleted_at IS NULL
				  AND (d.contact_id::text = $2 OR ($2 = '' AND d.organization_id::text = $3))
				  AND d.created_at > now() - interval '24 hours'
				  AND EXISTS (SELECT 1 FROM crm_events e WHERE e.entity_id = d.id AND e.type = 'deal.created' AND e.data->>'integration' = $4)
				ORDER BY d.created_at DESC LIMIT 1`, companyID, contactID, orgID, o.Provider).Scan(&dealID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if dealID == "" {
				stage := o.StageID
				var pipeline string
				if stage != "" {
					if err := tx.QueryRow(ctx, `SELECT pipeline_id::text FROM crm_stages WHERE id = $1 AND company_id = $2`, stage, companyID).Scan(&pipeline); err != nil {
						stage = ""
					}
				}
				if stage == "" {
					if err := tx.QueryRow(ctx, `
						SELECT p.id::text, s.id::text FROM crm_pipelines p JOIN crm_stages s ON s.pipeline_id = p.id
						WHERE p.company_id = $1 ORDER BY p.position, p.created_at, s.position, s.created_at LIMIT 1`, companyID).Scan(&pipeline, &stage); err != nil {
						return err
					}
				}
				source := o.SourceID
				if source != "" && belongs(ctx, tx, "crm_sources", companyID, source) != nil {
					source = ""
				}
				title := r.Title
				if title == "" {
					title = r.Name
				}
				pos, err := topPosition(ctx, tx, stage)
				if err != nil {
					return err
				}
				if err := tx.QueryRow(ctx, `
					INSERT INTO crm_deals (company_id, pipeline_id, stage_id, title, value_cents, contact_id, organization_id, owner_id, source_id, position)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id::text`,
					companyID, pipeline, stage, title, value, optional(contactID), optional(orgID), optional(owner), optional(source), pos).Scan(&dealID); err != nil {
					return err
				}
				if err := emit(ctx, tx, companyID, a, "deal", dealID, "deal.created", map[string]any{"target": title, "valueCents": value, "stageId": stage}); err != nil {
					return err
				}
				res.DealCreated = true
			}
		}
		res.DealID = dealID

		/* 4. Anotação: the message and anything without a field. */
		if r.Note != "" && (dealID != "" || contactID != "" || orgID != "") {
			var nid string
			if err := tx.QueryRow(ctx, `INSERT INTO crm_notes (company_id, deal_id, contact_id, organization_id, body, source)
				VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`,
				companyID, optional(dealID), optional(contactID), optional(orgID), r.Note, o.SourceName).Scan(&nid); err != nil {
				return err
			}
			entity, id := "contact", contactID
			if dealID != "" {
				entity, id = "deal", dealID
			} else if contactID == "" {
				entity, id = "organization", orgID
			}
			preview := []rune(r.Note)
			if len(preview) > 140 {
				preview = append(preview[:140], '…')
			}
			if err := emit(ctx, tx, companyID, a, entity, id, "note.created", map[string]any{"noteId": nid, "preview": string(preview)}); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

// fillContact completes empty fields of an existing contact.
func fillContact(ctx context.Context, q querier, companyID string, a Actor, id string, r Record, orgID string) (int, error) {
	var phone, mail, job, org, name string
	if err := q.QueryRow(ctx, `SELECT coalesce(phone, ''), coalesce(email::text, ''), coalesce(job_title, ''), coalesce(organization_id::text, ''), name
		FROM crm_contacts WHERE id = $1 FOR UPDATE`, id).Scan(&phone, &mail, &job, &org, &name); err != nil {
		return 0, err
	}
	var set setList
	by := map[string]string{}
	fields := []string{}
	for _, f := range []struct {
		col, key, cur, val string
	}{{"phone", "phone", phone, r.Phone}, {"email", "email", mail, r.Email}, {"job_title", "jobTitle", job, r.JobTitle}, {"organization_id", "organization", org, orgID}} {
		if f.cur == "" && f.val != "" {
			set.add(f.col, f.val)
			by[f.key] = a.Name
			fields = append(fields, f.key)
		}
	}
	if len(fields) == 0 {
		return 0, nil
	}
	set.sets = append(set.sets, "filled_by = filled_by || "+set.arg(by)+"::jsonb", "enriched_at = now()", "updated_at = now()")
	if _, err := q.Exec(ctx, `UPDATE crm_contacts SET `+strings.Join(set.sets, ", ")+` WHERE id = `+set.arg(id), set.args...); err != nil {
		return 0, err
	}
	return len(fields), emit(ctx, q, companyID, a, "contact", id, "contact.enriched", map[string]any{"target": name, "fields": fields})
}

func fillOrgCNPJ(ctx context.Context, q querier, companyID string, a Actor, id, cnpj string) (int, error) {
	var name string
	err := q.QueryRow(ctx, `UPDATE crm_organizations SET cnpj = $2, filled_by = filled_by || jsonb_build_object('cnpj', $3::text), updated_at = now()
		WHERE id = $1 AND cnpj IS NULL
		  AND NOT EXISTS (SELECT 1 FROM crm_organizations o WHERE o.company_id = $4 AND o.cnpj = $2 AND o.deleted_at IS NULL)
		RETURNING name`, id, cnpj, a.Name, companyID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	return 1, emit(ctx, q, companyID, a, "organization", id, "organization.enriched", map[string]any{"target": name, "fields": []string{"cnpj"}})
}
