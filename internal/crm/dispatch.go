package crm

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
)

// OutEvent is a crm_events row as sent to other systems.
type OutEvent struct {
	ID         int64
	Type       string
	EntityType string
	EntityID   string
	ActorKind  string
	ActorName  string
	Data       map[string]any
	CreatedAt  time.Time
}

/* ── HTTP sender with an SSRF guard ─────────────────────────────────────── */

type sender struct {
	client       *http.Client
	allowPrivate bool
}

var errPrivateTarget = errors.New("private address")

func blocked(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast()
}

func newSender(allowPrivate bool) *sender {
	s := &sender{allowPrivate: allowPrivate}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		// Checked at connect time, so DNS tricks can't point at internal hosts.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !allowPrivate && blocked(ip) {
					return nil, errPrivateTarget
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          20,
		IdleConnTimeout:       60 * time.Second,
	}
	s.client = &http.Client{
		Transport: tr,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return s
}

// checkHost refuses internal addresses up front (when saving the URL).
func (s *sender) checkHost(ctx context.Context, host string) error {
	if s == nil || s.allowPrivate {
		return nil
	}
	if host == "localhost" {
		return errPrivateTarget
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil // unknown now; the connect-time check still applies
	}
	for _, ip := range ips {
		if blocked(ip) {
			return errPrivateTarget
		}
	}
	return nil
}

// Delivery is the result of one POST, shown on the "Enviar teste" button.
type Delivery struct {
	OK       bool   `json:"ok"`
	Status   int    `json:"status"`
	Response string `json:"response,omitempty"`
	Error    string `json:"error,omitempty"`
}

func (s *sender) post(ctx context.Context, target, secret, event string, id int64, payload any) Delivery {
	body, err := json.Marshal(payload)
	if err != nil {
		return Delivery{Error: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return Delivery{Error: "Endereço inválido"}
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "GapCore-Webhooks/1.0")
	req.Header.Set("X-GapCore-Event", event)
	req.Header.Set("X-GapCore-Delivery", strconv.FormatInt(id, 10))
	req.Header.Set("X-GapCore-Signature", "sha256="+hmacHex(mac.Sum(nil)))
	res, err := s.client.Do(req)
	if err != nil {
		msg := "Não foi possível conectar ao endereço"
		if errors.Is(err, errPrivateTarget) {
			msg = "Endereço de rede interna não é permitido"
		} else if errors.Is(err, context.DeadlineExceeded) {
			msg = "O endereço demorou demais para responder"
		}
		return Delivery{Error: msg}
	}
	defer res.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(res.Body, 600))
	d := Delivery{Status: res.StatusCode, Response: string(snippet), OK: res.StatusCode >= 200 && res.StatusCode < 300}
	if !d.OK {
		d.Error = fmt.Sprintf("O endereço respondeu com erro %d", res.StatusCode)
	}
	return d
}

/* ── Payload ────────────────────────────────────────────────────────────── */

func (s *Service) payload(ctx context.Context, companyID string, e OutEvent) map[string]any {
	label := e.Type
	for _, o := range OutEvents {
		if o.Type == e.Type {
			label = o.Label
		}
	}
	p := map[string]any{
		"id": e.ID, "event": e.Type, "label": label, "createdAt": e.CreatedAt,
		"actor":  map[string]any{"kind": e.ActorKind, "name": e.ActorName},
		"entity": map[string]any{"type": e.EntityType, "id": e.EntityID},
		"data":   e.Data,
	}
	// The record as it is now, so the receiver doesn't need to call back.
	switch e.EntityType {
	case "deal":
		if d, err := s.store.Deal(ctx, companyID, e.EntityID); err == nil {
			p["deal"] = d
		}
	case "contact":
		if c, err := s.store.Contact(ctx, companyID, e.EntityID); err == nil {
			p["contact"] = c
		}
	case "organization":
		if o, err := s.store.Organization(ctx, companyID, e.EntityID); err == nil {
			p["organization"] = o
		}
	}
	return p
}

func (in Integration) wants(t string) bool {
	list, _ := in.Config["events"].([]any)
	return slices.ContainsFunc(list, func(v any) bool { s, _ := v.(string); return s == t })
}

/* ── Dispatcher ─────────────────────────────────────────────────────────── */

// RunDispatcher delivers new CRM events to every active "Avisar outro
// sistema" connection, in order, until ctx ends. A failing endpoint is retried
// with growing pauses (30 s … 30 min) and never blocks the others.
func (s *Service) RunDispatcher(ctx context.Context) {
	if s.ints == nil {
		return
	}
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.dispatchOnce(ctx)
		}
	}
}

func (s *Service) dispatchOnce(ctx context.Context) {
	due, err := s.ints.DueWebhooks(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "webhook dispatch: list failed", "err", err)
		}
		return
	}
	for _, in := range due {
		s.deliverPending(ctx, in)
	}
}

func (s *Service) deliverPending(ctx context.Context, in Integration) {
	events, err := s.ints.EventsAfter(ctx, in.CompanyID, in.Cursor, 25)
	if err != nil || len(events) == 0 {
		return
	}
	target, _ := in.Config["url"].(string)
	cursor, sent := in.Cursor, 0
	for _, e := range events {
		if in.wants(e.Type) {
			d := s.sender.post(ctx, target, in.SigningSecret, e.Type, e.ID, s.payload(ctx, in.CompanyID, e))
			if !d.OK {
				wait := time.Duration(30<<min(in.Failures, 6)) * time.Second
				if wait > 30*time.Minute {
					wait = 30 * time.Minute
				}
				_ = s.ints.Delivered(ctx, in.ID, cursor, sent, false)
				_ = s.ints.DeliveryFailed(ctx, in.ID, d.Error, time.Now().Add(wait))
				_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "out", OK: false,
					Summary: fmt.Sprintf("%s — vamos tentar de novo em %s", d.Error, humanWait(wait)), Detail: map[string]any{"event": e.Type, "status": d.Status, "response": d.Response}})
				return
			}
			sent++
			_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: in.CompanyID, IntegrationID: in.ID, Direction: "out", OK: true, Sent: 1,
				Summary: eventLabel(e.Type) + targetSuffix(e), Detail: map[string]any{"event": e.Type, "status": d.Status}})
		}
		cursor = e.ID
	}
	_ = s.ints.Delivered(ctx, in.ID, cursor, sent, true)
}

func eventLabel(t string) string {
	for _, o := range OutEvents {
		if o.Type == t {
			return o.Label
		}
	}
	return t
}

func targetSuffix(e OutEvent) string {
	if t, ok := e.Data["target"].(string); ok && t != "" {
		return ": " + t
	}
	return ""
}

func humanWait(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d s", int(d.Seconds()))
	}
	return fmt.Sprintf("%d min", int(d.Minutes()))
}

// TestSend posts a sample event right now, so people see it working.
func (s *Service) TestSend(ctx context.Context, u auth.User, id string) (Delivery, error) {
	if err := s.canManage(u); err != nil {
		return Delivery{}, err
	}
	in, err := s.ints.Integration(ctx, u.CompanyID, id)
	if err != nil {
		return Delivery{}, err
	}
	if in.Kind != KindWebhookOut {
		return Delivery{}, ErrNotFound
	}
	target, _ := in.Config["url"].(string)
	sample := map[string]any{
		"id": 0, "event": "test", "label": "Teste do GapCore", "createdAt": time.Now(), "test": true,
		"actor": map[string]any{"kind": "user", "name": u.Name},
		"deal": map[string]any{"title": "Negociação de teste", "valueCents": 150000, "status": "open",
			"contact": map[string]any{"name": "Cliente Teste", "phone": "11999998888"}},
	}
	d := s.sender.post(ctx, target, in.SigningSecret, "test", 0, sample)
	summary := "Teste enviado com sucesso"
	if !d.OK {
		summary = "Teste falhou: " + d.Error
	}
	_ = s.ints.LogIntegration(ctx, LogEntry{CompanyID: u.CompanyID, IntegrationID: in.ID, Direction: "out", OK: d.OK, Summary: summary,
		Detail: map[string]any{"status": d.Status, "response": d.Response}})
	return d, nil
}
