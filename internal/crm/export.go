package crm

// Exportar: deals, contacts and companies as a CSV that opens right in Excel
// (UTF-8 BOM, ";" separator, Brazilian number and date formats).

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

func centsBR(c int64) string {
	s := fmt.Sprintf("%.2f", float64(c)/100)
	return strings.Replace(s, ".", ",", 1)
}

func dateBR(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.In(brt).Format("02/01/2006 15:04")
}

func customCell(f CustomField, v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case bool:
		if x {
			return "Sim"
		}
		return "Não"
	case float64:
		if f.Type == "money" {
			return centsBR(int64(x))
		}
		return strings.Replace(fmt.Sprint(x), ".", ",", 1)
	case string:
		if f.Type == "date" {
			if d, err := time.Parse("2006-01-02", x); err == nil {
				return d.Format("02/01/2006")
			}
		}
	}
	return fmt.Sprint(v)
}

// Export writes entity ("deals" | "contacts" | "organizations") as CSV.
func (s *Service) Export(ctx context.Context, u auth.User, entity string, w io.Writer) error {
	pg, err := s.pgStore()
	if err != nil {
		return err
	}
	ent := map[string]string{"deals": "deal", "contacts": "contact", "organizations": "organization"}[entity]
	if ent == "" {
		return ErrNotFound
	}
	fields, err := pg.CustomFields(ctx, u.CompanyID, ent)
	if err != nil {
		return err
	}
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF}) // BOM: Excel reads UTF-8
	cw := csv.NewWriter(w)
	cw.Comma = ';'
	head := func(cols ...string) []string {
		for _, f := range fields {
			cols = append(cols, f.Label)
		}
		return cols
	}
	custom := func(row []string, m map[string]any) []string {
		for _, f := range fields {
			row = append(row, customCell(f, m[f.Key]))
		}
		return row
	}
	owner := ""
	if !seesAll(u) {
		owner = u.ID
	}
	switch entity {
	case "deals":
		pipes, err := s.store.Pipelines(ctx, u.CompanyID)
		if err != nil {
			return err
		}
		stage, pipe := map[string]string{}, map[string]string{}
		for _, p := range pipes {
			pipe[p.ID] = p.Name
			for _, st := range p.Stages {
				stage[st.ID] = st.Name
			}
		}
		deals, err := pg.Deals(ctx, u.CompanyID, DealFilter{OwnerID: owner, Limit: 100000})
		if err != nil {
			return err
		}
		_ = cw.Write(head("Negociação", "Valor (R$)", "Situação", "Funil", "Etapa", "Contato", "Telefone", "E-mail", "Empresa",
			"Responsável", "Fonte", "Qualificação", "Previsão de fechamento", "Motivo da perda", "Criada em", "Fechada em"))
		status := map[Status]string{StatusOpen: "Em andamento", StatusWon: "Vendida", StatusLost: "Perdida"}
		for _, d := range deals {
			var c ContactRef
			if d.Contact != nil {
				c = *d.Contact
			}
			name := func(r *Ref) string {
				if r == nil {
					return ""
				}
				return r.Name
			}
			ownerName := ""
			if d.Owner != nil {
				ownerName = d.Owner.Name
			}
			created := d.CreatedAt
			_ = cw.Write(custom([]string{d.Title, centsBR(d.ValueCents), status[d.Status], pipe[d.PipelineID], stage[d.StageID],
				c.Name, phoneBR(c.Phone), c.Email, name(d.Organization), ownerName, name(d.Source), fmt.Sprint(d.Rating), str(d.ExpectedCloseOn),
				name(d.LossReason), dateBR(&created), dateBR(d.ClosedAt)}, d.Custom))
		}
	case "contacts":
		open, err := pg.openDealsBy(ctx, u.CompanyID, "contact_id", owner)
		if err != nil {
			return err
		}
		for off := 0; ; off += 200 {
			list, err := pg.Contacts(ctx, u.CompanyID, ListFilter{Limit: 200, Offset: off})
			if err != nil {
				return err
			}
			if off == 0 {
				_ = cw.Write(head("Nome", "Telefone", "E-mail", "Cargo", "Empresa", "Responsável", "Negociações em andamento",
					"Quais negociações", "Valor em andamento (R$)", "Cadastrado em"))
			}
			for _, c := range list {
				org, own := "", ""
				if c.Organization != nil {
					org = c.Organization.Name
				}
				if c.Owner != nil {
					own = c.Owner.Name
				}
				created := c.CreatedAt
				od := open[c.ID]
				_ = cw.Write(custom([]string{c.Name, phoneBR(c.Phone), c.Email, c.JobTitle, org, own, fmt.Sprint(od.count),
					strings.Join(od.titles, " | "), centsBR(od.value), dateBR(&created)}, c.Custom))
			}
			if len(list) < 200 {
				break
			}
		}
	case "organizations":
		open, err := pg.openDealsBy(ctx, u.CompanyID, "organization_id", owner)
		if err != nil {
			return err
		}
		for off := 0; ; off += 200 {
			list, err := pg.Organizations(ctx, u.CompanyID, ListFilter{Limit: 200, Offset: off})
			if err != nil {
				return err
			}
			if off == 0 {
				_ = cw.Write(head("Nome", "Razão social", "CNPJ", "Telefone", "E-mail", "Site", "Segmento", "Endereço", "Cidade", "UF",
					"Responsável", "Contatos", "Negociações em andamento", "Quais negociações", "Valor em andamento (R$)", "Cadastrada em"))
			}
			for _, o := range list {
				own := ""
				if o.Owner != nil {
					own = o.Owner.Name
				}
				created := o.CreatedAt
				od := open[o.ID]
				_ = cw.Write(custom([]string{o.Name, o.LegalName, o.CNPJ, phoneBR(o.Phone), o.Email, o.Website, o.Segment, o.Address, o.City, o.State,
					own, fmt.Sprint(o.Contacts), fmt.Sprint(od.count), strings.Join(od.titles, " | "), centsBR(od.value), dateBR(&created)}, o.Custom))
			}
			if len(list) < 200 {
				break
			}
		}
	}
	cw.Flush()
	return cw.Error()
}

type openDeals struct {
	count  int
	value  int64
	titles []string
}

// openDealsBy: the open negotiations of each contact or company (col), for
// the export; a seller counts only their own.
func (s *PgStore) openDealsBy(ctx context.Context, companyID, col, ownerID string) (map[string]openDeals, error) {
	rows, err := s.db.Query(ctx, `SELECT `+col+`::text, count(*), coalesce(sum(value_cents), 0), array_agg(title ORDER BY created_at)
		FROM crm_deals WHERE company_id = $1 AND status = 'open' AND deleted_at IS NULL AND `+col+` IS NOT NULL
		AND ($2 = '' OR owner_id::text = $2) GROUP BY 1`, companyID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]openDeals{}
	for rows.Next() {
		var id string
		var o openDeals
		if err := rows.Scan(&id, &o.count, &o.value, &o.titles); err != nil {
			return nil, err
		}
		out[id] = o
	}
	return out, rows.Err()
}

// phoneBR writes a stored phone the way people read it — "(31) 97777-6666" —
// so spreadsheets keep it as text instead of turning it into a number.
func phoneBR(p string) string {
	d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, p)
	if (len(d) == 12 || len(d) == 13) && strings.HasPrefix(d, "55") {
		d = d[2:]
	}
	switch len(d) {
	case 11:
		return "(" + d[:2] + ") " + d[2:7] + "-" + d[7:]
	case 10:
		return "(" + d[:2] + ") " + d[2:6] + "-" + d[6:]
	case 0:
		return ""
	}
	return "+" + d
}
