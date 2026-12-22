package crm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/home"
)

// HomeData is what the store computes for the home screen; Home shapes it
// into the format the frontend's src/modules/crm/home.ts expects.
type HomeData struct {
	OpenCount      int
	OpenValueCents int64
	// Per bucket: value (cents) of the negotiations created, won and lost.
	Created, Won, Lost []int64
	WonCount           []int
	LostCount          []int
	Funnel             []FunnelStage
	Agenda             []AgendaItem
	Activity           []ActivityItem
}

type FunnelStage struct {
	Stage string  `json:"stage"`
	Count int     `json:"count"`
	Value float64 `json:"value"` // reais
}

type AgendaItem struct {
	ID          string `json:"id"`
	At          string `json:"at"`
	DurationMin int    `json:"durationMin"`
	Title       string `json:"title"`
	Who         string `json:"who"`
	Kind        string `json:"kind"` // meeting | video | call
}

type ActivityItem struct {
	ID     string `json:"id"`
	Who    string `json:"who"`
	What   string `json:"what"`
	Target string `json:"target"`
	At     string `json:"at"`
}

type metric struct {
	Series []float64 `json:"series"`
	Value  float64   `json:"value"`
	Trend  float64   `json:"trend"`
}

type highlight struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Home is the CRM's home.Provider. Sellers see their own numbers.
func (s *Service) Home(ctx context.Context, u auth.User, rng home.Range) (any, error) {
	now := time.Now()
	var from time.Time
	buckets := 7
	switch rng {
	case home.Day:
		from, buckets = now.Add(-24*time.Hour), 12
	case home.Month:
		from, buckets = now.AddDate(0, 0, -30), 15
	default:
		from = now.AddDate(0, 0, -7)
	}
	owner := ""
	if !seesAll(u) {
		owner = u.ID
	}
	d, ok, err := s.store.Home(ctx, u.CompanyID, owner, u.ID, from, now, buckets)
	if err != nil || !ok {
		return nil, err // no negotiation yet: the widgets show "Sem dados ainda"
	}

	// Pipeline curve: what was open at the start of the period plus what came
	// in since (an approximation that never invents values above today's).
	pipeline := metric{Value: float64(d.OpenValueCents) / 100, Series: make([]float64, buckets)}
	var created int64
	for _, c := range d.Created {
		created += c
	}
	base := max(d.OpenValueCents-created, 0)
	acc := base
	for i := range buckets {
		acc += d.Created[i]
		pipeline.Series[i] = float64(min(acc, max(d.OpenValueCents, base))) / 100
	}
	if base > 0 {
		pipeline.Trend = float64(d.OpenValueCents-base) * 100 / float64(base)
	}

	conv := metric{Series: make([]float64, buckets)}
	won, lost := 0, 0
	for i := range buckets {
		if t := d.WonCount[i] + d.LostCount[i]; t > 0 {
			conv.Series[i] = float64(d.WonCount[i]) * 100 / float64(t)
		}
		won += d.WonCount[i]
		lost += d.LostCount[i]
	}
	if won+lost > 0 {
		conv.Value = float64(won) * 100 / float64(won+lost)
	}

	goal, err := s.homeGoal(ctx, u)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"goal":       goal,
		"pipeline":   pipeline,
		"conversion": conv,
		"funnel":     d.Funnel,
		"agenda":     d.Agenda,
		"activity":   d.Activity,
		"badge":      0,
		"highlights": []highlight{
			{Label: "Em andamento", Value: fmt.Sprint(d.OpenCount)},
			{Label: "Pipeline", Value: brl(d.OpenValueCents)},
		},
	}, nil
}

// brl formats cents as "R$ 12.345" (no cents) for highlights.
func brl(cents int64) string {
	n := cents / 100
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(r)
	}
	return "R$ " + b.String()
}

// eventPhrase turns an event into the activity feed's "who what target".
func eventPhrase(typ string) string {
	switch typ {
	case "deal.created":
		return "criou a negociação"
	case "deal.stage_changed":
		return "avançou a negociação"
	case "deal.won":
		return "marcou venda em"
	case "deal.lost":
		return "marcou perda em"
	case "deal.reopened":
		return "reabriu"
	case "deal.updated":
		return "atualizou"
	case "deal.deleted", "contact.deleted", "organization.deleted":
		return "excluiu"
	case "deal.restored", "contact.restored", "organization.restored":
		return "restaurou"
	case "contact.created":
		return "cadastrou o contato"
	case "organization.created":
		return "cadastrou a empresa"
	case "organization.enriched", "contact.enriched":
		return "preencheu sozinho os dados de"
	case "note.created":
		return "fez uma anotação em"
	case "task.created":
		return "agendou uma tarefa:"
	case "task.completed":
		return "concluiu a tarefa"
	case "message.received":
		return "recebeu mensagem de"
	case "message.sent":
		return "enviou mensagem para"
	}
	return "alterou"
}
