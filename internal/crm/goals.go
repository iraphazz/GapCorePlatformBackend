package crm

// Metas por vendedor: a monthly revenue goal (and, if wanted, a number of
// sales) for each person and for the team. Achieved = the sales won in the
// month, Brasília time; the projection is the current pace carried to the
// end of the month ("no ritmo atual fecha R$ X").

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

// GoalCell is one metric of one row: the goal, what was done and where the
// month is heading. Target 0 = no goal set.
type GoalCell struct {
	Target           int64   `json:"target"`
	Achieved         int64   `json:"achieved"`
	Projected        int64   `json:"projected"`
	Percent          float64 `json:"percent"`
	ProjectedPercent float64 `json:"projectedPercent"`
}

// GoalRow is the team (User nil) or one person.
type GoalRow struct {
	User    *Person  `json:"user"`
	Revenue GoalCell `json:"revenue"`
	Deals   GoalCell `json:"deals"`
}

type Goals struct {
	Month       string    `json:"month"` // YYYY-MM
	DaysInMonth int       `json:"daysInMonth"`
	DaysElapsed float64   `json:"daysElapsed"`
	Rows        []GoalRow `json:"rows"`
}

// monthBounds: the month's first instant and the next month's, in Brasília.
func monthBounds(month string) (time.Time, time.Time, error) {
	t, err := time.ParseInLocation("2006-01", month, brt)
	if err != nil {
		return t, t, &FieldError{"month", "Mês inválido."}
	}
	return t, t.AddDate(0, 1, 0), nil
}

// project carries the pace so far to the end of the month. Before the first
// full day the pace isn't meaningful, so it counts at least one day.
func project(achieved int64, start, end, now time.Time) int64 {
	switch {
	case !now.Before(end):
		return achieved
	case now.Before(start):
		return 0
	}
	elapsed := math.Max(now.Sub(start).Hours()/24, 1)
	total := end.Sub(start).Hours() / 24
	return int64(math.Round(float64(achieved) * total / elapsed))
}

func pctOf(v, target int64) float64 {
	if target <= 0 {
		return 0
	}
	return math.Round(float64(v)*1000/float64(target)) / 10
}

func cell(target, achieved int64, start, end, now time.Time) GoalCell {
	c := GoalCell{Target: target, Achieved: achieved, Projected: project(achieved, start, end, now)}
	c.Percent, c.ProjectedPercent = pctOf(c.Achieved, target), pctOf(c.Projected, target)
	return c
}

/* ── Store ──────────────────────────────────────────────────────────────── */

type goalKey struct{ user, metric string }

// MonthGoals computes the month for the team and every active person
// (onlyUser: just that person, no team row).
func (s *PgStore) MonthGoals(ctx context.Context, companyID, month, onlyUser string, now time.Time) (Goals, error) {
	start, end, err := monthBounds(month)
	if err != nil {
		return Goals{}, err
	}
	g := Goals{Month: month, DaysInMonth: int(end.Sub(start).Hours()/24 + 0.5), Rows: []GoalRow{}}
	g.DaysElapsed = math.Round(math.Min(math.Max(now.Sub(start).Hours()/24, 0), float64(g.DaysInMonth))*10) / 10

	targets := map[goalKey]int64{}
	rows, err := s.db.Query(ctx, `SELECT coalesce(user_id::text, ''), metric, target FROM crm_goals WHERE company_id = $1 AND month = $2::date`,
		companyID, start.Format(time.DateOnly))
	if err != nil {
		return g, err
	}
	for rows.Next() {
		var k goalKey
		var t int64
		if err := rows.Scan(&k.user, &k.metric, &t); err != nil {
			rows.Close()
			return g, err
		}
		targets[k] = t
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return g, err
	}

	type won struct {
		count int64
		value int64
	}
	achieved := map[string]won{}
	var team won
	rows, err = s.db.Query(ctx, `SELECT coalesce(owner_id::text, ''), count(*), coalesce(sum(value_cents), 0) FROM crm_deals
		WHERE company_id = $1 AND status = 'won' AND deleted_at IS NULL AND closed_at >= $2 AND closed_at < $3
		GROUP BY owner_id`, companyID, start, end)
	if err != nil {
		return g, err
	}
	for rows.Next() {
		var owner string
		var w won
		if err := rows.Scan(&owner, &w.count, &w.value); err != nil {
			rows.Close()
			return g, err
		}
		achieved[owner] = w
		team.count += w.count
		team.value += w.value
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return g, err
	}

	row := func(user *Person, uid string, w won) GoalRow {
		return GoalRow{User: user,
			Revenue: cell(targets[goalKey{uid, "revenue"}], w.value, start, end, now),
			Deals:   cell(targets[goalKey{uid, "deals"}], w.count, start, end, now)}
	}
	if onlyUser == "" {
		g.Rows = append(g.Rows, row(nil, "", team))
	}
	people, err := s.Users(ctx, companyID)
	if err != nil {
		return g, err
	}
	for _, p := range people {
		if onlyUser != "" && p.ID != onlyUser {
			continue
		}
		p := p
		g.Rows = append(g.Rows, row(&p, p.ID, achieved[p.ID]))
	}
	return g, nil
}

func (s *PgStore) SetGoal(ctx context.Context, companyID, month, userID, metric string, target int64) error {
	start, _, err := monthBounds(month)
	if err != nil {
		return err
	}
	if target == 0 {
		_, err := s.db.Exec(ctx, `DELETE FROM crm_goals WHERE company_id = $1 AND month = $2::date AND metric = $3
			AND user_id IS NOT DISTINCT FROM nullif($4, '')::uuid`, companyID, start.Format(time.DateOnly), metric, userID)
		return err
	}
	if userID != "" {
		if err := belongs(ctx, s.db, "users", companyID, userID); err != nil {
			return err
		}
	}
	// A new target can be passed again: the 50% / 100% notices reset when it changes.
	_, err = s.db.Exec(ctx, `INSERT INTO crm_goals (company_id, user_id, month, metric, target)
		VALUES ($1, nullif($4, '')::uuid, $2::date, $3, $5)
		ON CONFLICT (company_id, user_id, month, metric) DO UPDATE SET target = EXCLUDED.target, updated_at = now(),
			alerted_half = CASE WHEN EXCLUDED.target = crm_goals.target THEN crm_goals.alerted_half END,
			alerted_full = CASE WHEN EXCLUDED.target = crm_goals.target THEN crm_goals.alerted_full END`,
		companyID, start.Format(time.DateOnly), metric, userID, target)
	return err
}

/* ── Service ────────────────────────────────────────────────────────────── */

// thisMonth is the current month in Brasília (YYYY-MM).
func thisMonth(now time.Time) string { return now.In(brt).Format("2006-01") }

// Goals: managers see the team and everyone; a seller only their own goal.
func (s *Service) Goals(ctx context.Context, u auth.User, month string) (Goals, error) {
	pg, err := s.pgStore()
	if err != nil {
		return Goals{}, err
	}
	if month == "" {
		month = thisMonth(time.Now())
	}
	only := ""
	if !seesAll(u) {
		only = u.ID
	}
	return pg.MonthGoals(ctx, u.CompanyID, month, only, time.Now())
}

type GoalChange struct {
	Month  string `json:"month"`
	UserID string `json:"userId"` // "" = the team
	Metric string `json:"metric"` // revenue | deals
	Target int64  `json:"target"` // cents or sales; 0 removes it
}

func (s *Service) SetGoal(ctx context.Context, u auth.User, c GoalChange) (Goals, error) {
	if err := canConfigure(u); err != nil {
		return Goals{}, err
	}
	pg, err := s.pgStore()
	if err != nil {
		return Goals{}, err
	}
	start, _, err := monthBounds(c.Month)
	if err != nil {
		return Goals{}, err
	}
	now := time.Now().In(brt)
	cur := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, brt)
	if start.Before(cur.AddDate(0, -12, 0)) || start.After(cur.AddDate(0, 12, 0)) {
		return Goals{}, &FieldError{"month", "Escolha um mês de até um ano atrás ou à frente."}
	}
	if c.Metric != "revenue" && c.Metric != "deals" {
		return Goals{}, &FieldError{"metric", "Escolha receita ou quantidade de vendas."}
	}
	if c.UserID != "" && !IsID(c.UserID) {
		return Goals{}, ErrInvalidRef
	}
	if c.Target < 0 || (c.Metric == "revenue" && c.Target > 1e13) || (c.Metric == "deals" && c.Target > 100000) {
		return Goals{}, &FieldError{"target", "Valor de meta inválido."}
	}
	if err := pg.SetGoal(ctx, u.CompanyID, c.Month, c.UserID, c.Metric, c.Target); err != nil {
		return Goals{}, err
	}
	return pg.MonthGoals(ctx, u.CompanyID, c.Month, "", time.Now())
}

// HomeGoal is the home screen's "Minha meta" (sellers) or "Meta da equipe".
type HomeGoal struct {
	Team   bool     `json:"team"`
	Metric string   `json:"metric"`
	Month  string   `json:"month"`
	Cell   GoalCell `json:"cell"`
}

// homeGoal picks the row (own or team) and the metric (revenue first).
func (s *Service) homeGoal(ctx context.Context, u auth.User) (*HomeGoal, error) {
	if s.pg == nil {
		return nil, nil
	}
	g, err := s.Goals(ctx, u, "")
	if err != nil || len(g.Rows) == 0 {
		return nil, err
	}
	r := g.Rows[0] // the team for managers, their own row for sellers
	if !seesAll(u) {
		for _, x := range g.Rows {
			if x.User != nil && x.User.ID == u.ID {
				r = x
			}
		}
	}
	h := &HomeGoal{Team: r.User == nil, Month: g.Month}
	switch {
	case r.Revenue.Target > 0:
		h.Metric, h.Cell = "revenue", r.Revenue
	case r.Deals.Target > 0:
		h.Metric, h.Cell = "deals", r.Deals
	default:
		return nil, nil
	}
	return h, nil
}

/* ── HTTP ───────────────────────────────────────────────────────────────── */

func (h *Handler) goalRoutes(handle func(string, httpx.HandlerFunc)) {
	handle("GET /api/crm/goals", h.goals)
	handle("PUT /api/crm/goals", h.setGoal)
}

func (h *Handler) goals(w http.ResponseWriter, r *http.Request) error {
	g, err := h.svc.Goals(r.Context(), actor(r), r.URL.Query().Get("month"))
	return write(w, http.StatusOK, "goals", g, err)
}

func (h *Handler) setGoal(w http.ResponseWriter, r *http.Request) error {
	var in GoalChange
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		return err
	}
	g, err := h.svc.SetGoal(r.Context(), actor(r), in)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return write(w, http.StatusOK, "goals", g, err)
}
