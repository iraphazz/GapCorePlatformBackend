package crm

// Relatórios: what was sold, lost and created in a period, by stage, seller,
// source and loss reason, plus the forecast of open negotiations.

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

type ReportFilter struct {
	From, To   time.Time
	PipelineID string
	OwnerID    string
}

type CountValue struct {
	Count int   `json:"count"`
	Value int64 `json:"value"` // cents
}

type ReportRow struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Count int    `json:"count"`
	Value int64  `json:"value"`
	// Per-row extras (seller and source rows).
	Won     int   `json:"won"`
	WonVal  int64 `json:"wonValue"`
	Lost    int   `json:"lost"`
	Open    int   `json:"open"`
	OpenVal int64 `json:"openValue"`
	Tasks   int   `json:"tasksDone"`
}

type Report struct {
	Created     CountValue  `json:"created"`
	Won         CountValue  `json:"won"`
	Lost        CountValue  `json:"lost"`
	Open        CountValue  `json:"open"`
	Conversion  float64     `json:"conversion"` // % won of closed
	AvgTicket   int64       `json:"avgTicket"`
	AvgCycle    float64     `json:"avgCycleDays"`
	Stages      []ReportRow `json:"stages"`
	Owners      []ReportRow `json:"owners"`
	Sources     []ReportRow `json:"sources"`
	LossReasons []ReportRow `json:"lossReasons"`
	// Series: one point per day (or week when the period is long).
	Series    []SeriesPoint `json:"series"`
	Forecast  []ReportRow   `json:"forecast"` // open value by expected month
	Tasks     TaskSummary   `json:"tasks"`
	TasksDone int           `json:"tasksDone"`
}

type SeriesPoint struct {
	Date    string `json:"date"`
	Created int    `json:"created"`
	Won     int64  `json:"won"`
	Lost    int64  `json:"lost"`
}

func (s *PgStore) Report(ctx context.Context, companyID string, f ReportFilter) (Report, error) {
	r := Report{Stages: []ReportRow{}, Owners: []ReportRow{}, Sources: []ReportRow{}, LossReasons: []ReportRow{}, Series: []SeriesPoint{}, Forecast: []ReportRow{}}
	const scope = ` d.company_id = $1 AND d.deleted_at IS NULL AND ($2 = '' OR d.pipeline_id::text = $2) AND ($3 = '' OR d.owner_id::text = $3) `
	args := []any{companyID, f.PipelineID, f.OwnerID, f.From, f.To}

	err := s.db.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE d.created_at >= $4 AND d.created_at < $5),
		coalesce(sum(d.value_cents) FILTER (WHERE d.created_at >= $4 AND d.created_at < $5), 0),
		count(*) FILTER (WHERE d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5),
		coalesce(sum(d.value_cents) FILTER (WHERE d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5), 0),
		count(*) FILTER (WHERE d.status = 'lost' AND d.closed_at >= $4 AND d.closed_at < $5),
		coalesce(sum(d.value_cents) FILTER (WHERE d.status = 'lost' AND d.closed_at >= $4 AND d.closed_at < $5), 0),
		count(*) FILTER (WHERE d.status = 'open'),
		coalesce(sum(d.value_cents) FILTER (WHERE d.status = 'open'), 0),
		coalesce(avg(extract(epoch FROM d.closed_at - d.created_at) / 86400) FILTER (WHERE d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5), 0)
		FROM crm_deals d WHERE`+scope, args...).Scan(&r.Created.Count, &r.Created.Value, &r.Won.Count, &r.Won.Value,
		&r.Lost.Count, &r.Lost.Value, &r.Open.Count, &r.Open.Value, &r.AvgCycle)
	if err != nil {
		return r, err
	}
	if t := r.Won.Count + r.Lost.Count; t > 0 {
		r.Conversion = float64(r.Won.Count) * 100 / float64(t)
	}
	if r.Won.Count > 0 {
		r.AvgTicket = r.Won.Value / int64(r.Won.Count)
	}

	collect := func(sql string, scan func(pgx.Rows, *ReportRow) error) ([]ReportRow, error) {
		rows, err := s.db.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []ReportRow{}
		for rows.Next() {
			var x ReportRow
			if err := scan(rows, &x); err != nil {
				return nil, err
			}
			out = append(out, x)
		}
		return out, rows.Err()
	}
	simple := func(rows pgx.Rows, x *ReportRow) error { return rows.Scan(&x.ID, &x.Name, &x.Count, &x.Value) }

	// Open negotiations by stage, in funnel order (stages of the chosen funil, or of all).
	if r.Stages, err = collect(`SELECT s.id::text, s.name, count(d.id), coalesce(sum(d.value_cents), 0)
		FROM crm_stages s JOIN crm_pipelines p ON p.id = s.pipeline_id
		LEFT JOIN crm_deals d ON d.stage_id = s.id AND d.status = 'open' AND`+scope+`
		WHERE s.company_id = $1 AND ($2 = '' OR s.pipeline_id::text = $2) AND $4::timestamptz IS NOT NULL AND $5::timestamptz IS NOT NULL
		GROUP BY s.id, s.name, p.position, p.created_at, s.position ORDER BY p.position, p.created_at, s.position`, simple); err != nil {
		return r, err
	}
	sellerScan := func(rows pgx.Rows, x *ReportRow) error {
		return rows.Scan(&x.ID, &x.Name, &x.Count, &x.Value, &x.Won, &x.WonVal, &x.Lost, &x.Open, &x.OpenVal)
	}
	if r.Owners, err = collect(`SELECT coalesce(u.id::text, ''), coalesce(u.name, 'Sem responsável'),
		count(*) FILTER (WHERE d.created_at >= $4 AND d.created_at < $5),
		coalesce(sum(d.value_cents) FILTER (WHERE d.created_at >= $4 AND d.created_at < $5), 0),
		count(*) FILTER (WHERE d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5),
		coalesce(sum(d.value_cents) FILTER (WHERE d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5), 0),
		count(*) FILTER (WHERE d.status = 'lost' AND d.closed_at >= $4 AND d.closed_at < $5),
		count(*) FILTER (WHERE d.status = 'open'),
		coalesce(sum(d.value_cents) FILTER (WHERE d.status = 'open'), 0)
		FROM crm_deals d LEFT JOIN users u ON u.id = d.owner_id WHERE`+scope+`
		GROUP BY u.id, u.name ORDER BY 6 DESC, 8 DESC`, sellerScan); err != nil {
		return r, err
	}
	// Tasks done per seller in the period.
	trows, err := s.db.Query(ctx, `SELECT coalesce(owner_id::text, ''), count(*) FROM crm_tasks
		WHERE company_id = $1 AND deleted_at IS NULL AND done_at >= $4 AND done_at < $5 AND ($3 = '' OR owner_id::text = $3) AND $2::text IS NOT NULL
		GROUP BY owner_id`, args...)
	if err != nil {
		return r, err
	}
	done := map[string]int{}
	for trows.Next() {
		var id string
		var n int
		if err := trows.Scan(&id, &n); err != nil {
			trows.Close()
			return r, err
		}
		done[id] = n
		r.TasksDone += n
	}
	trows.Close()
	for i := range r.Owners {
		r.Owners[i].Tasks = done[r.Owners[i].ID]
	}

	if r.Sources, err = collect(`SELECT coalesce(src.id::text, ''), coalesce(src.name, 'Sem fonte'),
		count(*) FILTER (WHERE d.created_at >= $4 AND d.created_at < $5),
		coalesce(sum(d.value_cents) FILTER (WHERE d.created_at >= $4 AND d.created_at < $5), 0),
		count(*) FILTER (WHERE d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5),
		coalesce(sum(d.value_cents) FILTER (WHERE d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5), 0),
		count(*) FILTER (WHERE d.status = 'lost' AND d.closed_at >= $4 AND d.closed_at < $5),
		count(*) FILTER (WHERE d.status = 'open'),
		coalesce(sum(d.value_cents) FILTER (WHERE d.status = 'open'), 0)
		FROM crm_deals d LEFT JOIN crm_sources src ON src.id = d.source_id WHERE`+scope+`
		GROUP BY src.id, src.name HAVING count(*) FILTER (WHERE d.created_at >= $4 AND d.created_at < $5 OR d.closed_at >= $4 AND d.closed_at < $5 OR d.status = 'open') > 0
		ORDER BY 3 DESC`, sellerScan); err != nil {
		return r, err
	}
	if r.LossReasons, err = collect(`SELECT coalesce(lr.id::text, ''), coalesce(lr.name, 'Sem motivo'), count(*), coalesce(sum(d.value_cents), 0)
		FROM crm_deals d LEFT JOIN crm_loss_reasons lr ON lr.id = d.loss_reason_id
		WHERE`+scope+`AND d.status = 'lost' AND d.closed_at >= $4 AND d.closed_at < $5
		GROUP BY lr.id, lr.name ORDER BY 3 DESC`, simple); err != nil {
		return r, err
	}
	if r.Forecast, err = collect(`SELECT to_char(coalesce(d.expected_close_on, date '1900-01-01'), 'YYYY-MM'),
		CASE WHEN d.expected_close_on IS NULL THEN 'Sem previsão' ELSE to_char(d.expected_close_on, 'MM/YYYY') END,
		count(*), coalesce(sum(d.value_cents), 0)
		FROM crm_deals d WHERE`+scope+`AND d.status = 'open' AND $4::timestamptz IS NOT NULL AND $5::timestamptz IS NOT NULL
		GROUP BY 1, 2 ORDER BY min(d.expected_close_on) NULLS LAST LIMIT 13`, simple); err != nil {
		return r, err
	}

	// Series by day (≤ 62 days) or by week.
	unit := "day"
	if f.To.Sub(f.From) > 62*24*time.Hour {
		unit = "week"
	}
	srows, err := s.db.Query(ctx, `
		WITH b AS (SELECT generate_series(date_trunc('`+unit+`', $4::timestamptz AT TIME ZONE 'America/Sao_Paulo'),
		                                   ($5::timestamptz - interval '1 second') AT TIME ZONE 'America/Sao_Paulo', interval '1 `+unit+`') AS day)
		SELECT to_char(b.day, 'YYYY-MM-DD'),
		  (SELECT count(*) FROM crm_deals d WHERE`+scope+`AND d.created_at >= $4 AND d.created_at < $5
		     AND date_trunc('`+unit+`', d.created_at AT TIME ZONE 'America/Sao_Paulo') = b.day),
		  (SELECT coalesce(sum(value_cents), 0) FROM crm_deals d WHERE`+scope+`AND d.status = 'won' AND d.closed_at >= $4 AND d.closed_at < $5
		     AND date_trunc('`+unit+`', d.closed_at AT TIME ZONE 'America/Sao_Paulo') = b.day),
		  (SELECT coalesce(sum(value_cents), 0) FROM crm_deals d WHERE`+scope+`AND d.status = 'lost' AND d.closed_at >= $4 AND d.closed_at < $5
		     AND date_trunc('`+unit+`', d.closed_at AT TIME ZONE 'America/Sao_Paulo') = b.day)
		FROM b ORDER BY b.day LIMIT 400`, args...)
	if err != nil {
		return r, err
	}
	defer srows.Close()
	for srows.Next() {
		var p SeriesPoint
		if err := srows.Scan(&p.Date, &p.Created, &p.Won, &p.Lost); err != nil {
			return r, err
		}
		r.Series = append(r.Series, p)
	}
	if err := srows.Err(); err != nil {
		return r, err
	}
	r.Tasks, err = s.TaskSummary(ctx, companyID, f.OwnerID)
	return r, err
}

func (s *Service) Report(ctx context.Context, u auth.User, f ReportFilter) (Report, error) {
	pg, err := s.pgStore()
	if err != nil {
		return Report{}, err
	}
	if !seesAll(u) {
		f.OwnerID = u.ID
	}
	if f.To.IsZero() {
		f.To = time.Now()
	}
	if f.From.IsZero() || !f.From.Before(f.To) {
		f.From = f.To.AddDate(0, 0, -30)
	}
	if f.To.Sub(f.From) > 366*3*24*time.Hour {
		f.From = f.To.AddDate(-3, 0, 0)
	}
	return pg.Report(ctx, u.CompanyID, f)
}
