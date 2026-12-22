package crm

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestProjection(t *testing.T) {
	start, end, err := monthBounds("2026-11") // 30 days
	if err != nil {
		t.Fatal(err)
	}
	if !start.Equal(time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("the month starts at midnight in Brasília: %v", start.UTC())
	}
	cases := []struct {
		name     string
		achieved int64
		now      time.Time
		want     int64
	}{
		{"10 days in, 10 000 done → 30 000", 10000, start.AddDate(0, 0, 10), 30000},
		{"half the month, 5 sales → 10", 5, start.Add(15 * 24 * time.Hour), 10},
		{"first hours count as one day", 1000, start.Add(3 * time.Hour), 30000},
		{"month over: what was done", 7000, end.Add(time.Hour), 7000},
		{"month ahead: nothing yet", 0, start.Add(-time.Hour), 0},
		{"nothing sold: zero", 0, start.AddDate(0, 0, 20), 0},
	}
	for _, c := range cases {
		if got := project(c.achieved, start, end, c.now); got != c.want {
			t.Errorf("%s: project = %d, want %d", c.name, got, c.want)
		}
	}
	c := cell(40000, 10000, start, end, start.AddDate(0, 0, 10))
	if c.Percent != 25 || c.Projected != 30000 || c.ProjectedPercent != 75 {
		t.Fatalf("cell: %+v", c)
	}
	if pctOf(1, 3) != 33.3 || pctOf(5, 0) != 0 {
		t.Fatal("pctOf")
	}
	if _, _, err := monthBounds("2026-13"); err == nil {
		t.Fatal("invalid month")
	}
}

func TestMonthGoals(t *testing.T) {
	tc := newTestCompany(t)
	ctx := context.Background()
	now := time.Now()
	month := thisMonth(now)
	start, end, _ := monthBounds(month)

	win := func(owner string, cents int64, at time.Time) {
		t.Helper()
		d, err := tc.pg.CreateDeal(ctx, tc.id, actorOf(tc.admin), NewDeal{Title: "Venda", ValueCents: cents, OwnerID: owner})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tc.pg.SetDealStatus(ctx, tc.id, actorOf(tc.admin), d.ID, StatusWon, "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := tc.pool.Exec(ctx, `UPDATE crm_deals SET closed_at = $2 WHERE id = $1`, d.ID, at); err != nil {
			t.Fatal(err)
		}
	}
	win(tc.sellerA.ID, 100000, start.Add(time.Hour))
	win(tc.sellerA.ID, 50000, start.Add(2*time.Hour))
	win(tc.sellerB.ID, 30000, start.Add(3*time.Hour))
	// 23:30 in Brasília on the last day of last month (02:30 UTC today): last month's.
	win(tc.sellerA.ID, 999900, start.Add(-30*time.Minute))
	// The first minute of next month: next month's.
	win(tc.sellerA.ID, 888800, end)
	// Lost and open deals don't count.
	lost, _ := tc.pg.CreateDeal(ctx, tc.id, actorOf(tc.admin), NewDeal{Title: "Perdida", ValueCents: 777700, OwnerID: tc.sellerA.ID})
	_, _ = tc.pg.SetDealStatus(ctx, tc.id, actorOf(tc.admin), lost.ID, StatusLost, "", "")

	for _, g := range []GoalChange{
		{Month: month, Metric: "revenue", Target: 400000},
		{Month: month, UserID: tc.sellerA.ID, Metric: "revenue", Target: 200000},
		{Month: month, UserID: tc.sellerA.ID, Metric: "deals", Target: 4},
		{Month: month, UserID: tc.sellerB.ID, Metric: "revenue", Target: 100000},
	} {
		if _, err := tc.svc.SetGoal(ctx, tc.admin, g); err != nil {
			t.Fatal(err)
		}
	}
	g, err := tc.svc.Goals(ctx, tc.admin, month)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]GoalRow{}
	for _, r := range g.Rows {
		key := "team"
		if r.User != nil {
			key = r.User.ID
		}
		rows[key] = r
	}
	if r := rows["team"]; r.Revenue.Target != 400000 || r.Revenue.Achieved != 180000 || r.Deals.Achieved != 3 {
		t.Fatalf("team: %+v", r)
	}
	if r := rows[tc.sellerA.ID]; r.Revenue.Achieved != 150000 || r.Revenue.Percent != 75 || r.Deals.Achieved != 2 || r.Deals.Percent != 50 {
		t.Fatalf("Ana: %+v", r)
	}
	if r := rows[tc.sellerB.ID]; r.Revenue.Achieved != 30000 || r.Revenue.Percent != 30 {
		t.Fatalf("Bruno: %+v", r)
	}
	if g.Rows[0].User != nil {
		t.Fatal("the team comes first")
	}

	// A seller sees only their own goal; can't set goals.
	mine, err := tc.svc.Goals(ctx, tc.sellerA, month)
	if err != nil || len(mine.Rows) != 1 || mine.Rows[0].User == nil || mine.Rows[0].User.ID != tc.sellerA.ID {
		t.Fatalf("seller view: %+v %v", mine.Rows, err)
	}
	if _, err := tc.svc.SetGoal(ctx, tc.sellerA, GoalChange{Month: month, Metric: "revenue", Target: 1}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("seller set: %v", err)
	}
	if h, _ := tc.svc.homeGoal(ctx, tc.sellerA); h == nil || h.Team || h.Metric != "revenue" || h.Cell.Achieved != 150000 {
		t.Fatalf("home goal (seller): %+v", h)
	}
	if h, _ := tc.svc.homeGoal(ctx, tc.admin); h == nil || !h.Team || h.Cell.Target != 400000 {
		t.Fatalf("home goal (team): %+v", h)
	}

	// 0 removes a goal; bad inputs are refused.
	if _, err := tc.svc.SetGoal(ctx, tc.admin, GoalChange{Month: month, UserID: tc.sellerB.ID, Metric: "revenue", Target: 0}); err != nil {
		t.Fatal(err)
	}
	g, _ = tc.svc.Goals(ctx, tc.admin, month)
	for _, r := range g.Rows {
		if r.User != nil && r.User.ID == tc.sellerB.ID && r.Revenue.Target != 0 {
			t.Fatal("goal should be removed")
		}
	}
	for _, bad := range []GoalChange{
		{Month: "2020-01", Metric: "revenue", Target: 1},
		{Month: month, Metric: "lucro", Target: 1},
		{Month: month, Metric: "deals", Target: -3},
		{Month: month, UserID: "11111111-1111-1111-1111-111111111111", Metric: "deals", Target: 3},
	} {
		if _, err := tc.svc.SetGoal(ctx, tc.admin, bad); err == nil {
			t.Errorf("should refuse %+v", bad)
		}
	}
}
