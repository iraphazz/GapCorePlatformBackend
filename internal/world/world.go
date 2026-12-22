// Package world serves the businesses of a city for GapCore World.
//
// They come from OpenStreetMap through public Overpass servers, which take 30 s
// or more and fail often. So a city is fetched once, in the background, and
// kept in Postgres for every company: the first search of a city waits, every
// other one is instant. A search never waits on the HTTP request: the API
// answers "loading" and the screen asks again, which also keeps it under the
// server's write timeout.
package world

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Gapcore/GapCorePlatformBackend/internal/auth"
	"github.com/Gapcore/GapCorePlatformBackend/internal/platform/httpx"
)

const (
	// Businesses change slowly; after this a city refreshes in the background
	// while people keep seeing the saved list.
	maxAge = 30 * 24 * time.Hour
	// A city with nothing may just be missing from a mirror: try again sooner.
	maxAgeEmpty = 24 * time.Hour
	// Public servers limit each address to a couple of queries at a time, so
	// warming up goes slowly and always gives way to a person searching.
	warmPause = 15 * time.Second
	// A person's search gets a second chance: the servers fail in bursts.
	retryPause = 5 * time.Second
)

// Capitals are fetched ahead of time, so the most searched cities are instant.
var Capitals = []int{
	3550308, 3304557, 3106200, 5300108, 2927408, 2304400, 4106902, 1302603, 2611606,
	4314902, 1501402, 5208707, 2111300, 2704302, 2408102, 5002704, 2211001, 2507507,
	2800308, 5103403, 1100205, 4205407, 1200401, 1600303, 1400100, 1721000, 3205309,
}

// Cached is the saved list of a city.
type Cached struct {
	Elements  json.RawMessage
	FetchedAt time.Time
}

type Store interface {
	Get(ctx context.Context, ibge int) (*Cached, error)
	Put(ctx context.Context, ibge int, elements json.RawMessage) error
}

type Fetcher interface {
	Fetch(ctx context.Context, ibge int) (json.RawMessage, error)
}

type Service struct {
	store   Store
	fetcher Fetcher
	log     *slog.Logger

	retryPause time.Duration
	warmPause  time.Duration

	mu      sync.Mutex
	running map[int]chan struct{}
	failed  map[int]bool
}

func NewService(store Store, fetcher Fetcher, log *slog.Logger) *Service {
	return &Service{
		store: store, fetcher: fetcher, log: log, retryPause: retryPause, warmPause: warmPause,
		running: map[int]chan struct{}{}, failed: map[int]bool{},
	}
}

// Lookup returns the saved list, or nil while it is being fetched (a fetch
// starts if none is running). ErrBusy reports a fetch that failed; the next
// Lookup tries again.
func (s *Service) Lookup(ctx context.Context, ibge int) (*Cached, error) {
	c, err := s.store.Get(ctx, ibge)
	if err != nil {
		return nil, err
	}
	if c != nil {
		if stale(c, time.Now()) {
			s.start(ibge, 1)
		}
		return c, nil
	}
	s.mu.Lock()
	failed := s.failed[ibge]
	delete(s.failed, ibge)
	s.mu.Unlock()
	if failed {
		return nil, ErrBusy
	}
	s.start(ibge, 2)
	return nil, nil
}

func stale(c *Cached, now time.Time) bool {
	limit := maxAge
	if isEmpty(c.Elements) {
		limit = maxAgeEmpty
	}
	return now.Sub(c.FetchedAt) > limit
}

// start fetches a city once, however many people ask for it. The returned
// channel closes when the fetch ends. The fetch outlives the request: closing
// the screen doesn't waste it.
func (s *Service) start(ibge, attempts int) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if done, ok := s.running[ibge]; ok {
		return done
	}
	done := make(chan struct{})
	s.running[ibge] = done
	go func() {
		err := s.refresh(ibge)
		for n := 1; err != nil && n < attempts; n++ {
			time.Sleep(s.retryPause)
			err = s.refresh(ibge)
		}
		s.mu.Lock()
		delete(s.running, ibge)
		if err != nil {
			s.failed[ibge] = true
		}
		s.mu.Unlock()
		close(done)
	}()
	return done
}

func (s *Service) refresh(ibge int) error {
	ctx := context.Background()
	began := time.Now()
	elements, err := s.fetcher.Fetch(ctx, ibge)
	if err == nil {
		err = s.store.Put(ctx, ibge, elements)
	}
	if err != nil {
		s.log.Warn("world: city fetch failed", "ibge", ibge, "err", err, "took", time.Since(began))
		return err
	}
	s.log.Info("world: city saved", "ibge", ibge, "bytes", len(elements), "took", time.Since(began))
	return nil
}

// Warm fetches the cities that aren't saved yet, one at a time.
func (s *Service) Warm(ctx context.Context, cities []int) {
	for _, ibge := range cities {
		c, err := s.store.Get(ctx, ibge)
		if err != nil || (c != nil && !stale(c, time.Now())) {
			continue
		}
		if !s.idle(ctx) {
			return
		}
		select {
		case <-s.start(ibge, 1):
		case <-ctx.Done():
			return
		}
		// Nobody is waiting for this one: a failure stays silent.
		s.mu.Lock()
		delete(s.failed, ibge)
		s.mu.Unlock()
		select {
		case <-time.After(s.warmPause):
		case <-ctx.Done():
			return
		}
	}
}

// idle waits until no fetch is running. False means the context ended.
func (s *Service) idle(ctx context.Context) bool {
	for {
		s.mu.Lock()
		var busy <-chan struct{}
		for _, done := range s.running {
			busy = done
			break
		}
		s.mu.Unlock()
		if busy == nil {
			return ctx.Err() == nil
		}
		select {
		case <-busy:
		case <-ctx.Done():
			return false
		}
	}
}

/* ── Postgres ───────────────────────────────────────────────────────────── */

type PgStore struct{ db *pgxpool.Pool }

func NewPgStore(db *pgxpool.Pool) *PgStore { return &PgStore{db: db} }

func (p *PgStore) Get(ctx context.Context, ibge int) (*Cached, error) {
	var c Cached
	var text string
	err := p.db.QueryRow(ctx, `SELECT elements::text, fetched_at FROM world_city_businesses WHERE ibge = $1`, ibge).Scan(&text, &c.FetchedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Elements = json.RawMessage(text)
	return &c, nil
}

func (p *PgStore) Put(ctx context.Context, ibge int, elements json.RawMessage) error {
	_, err := p.db.Exec(ctx, `INSERT INTO world_city_businesses (ibge, elements) VALUES ($1, $2::jsonb)
		ON CONFLICT (ibge) DO UPDATE SET elements = EXCLUDED.elements, fetched_at = now()`, ibge, string(elements))
	return err
}

/* ── HTTP ───────────────────────────────────────────────────────────────── */

var errBusy = httpx.NewError(http.StatusServiceUnavailable, "overpass_busy", "O servidor do OpenStreetMap está ocupado agora. Espere alguns segundos e tente de novo.")

type Handler struct {
	svc  *Service
	auth *auth.Handler
	log  *slog.Logger
}

func NewHandler(svc *Service, authHTTP *auth.Handler, log *slog.Logger) *Handler {
	return &Handler{svc: svc, auth: authHTTP, log: log}
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("GET /api/world/cities/{ibge}/businesses", h.auth.RequireModule("world")(httpx.Handle(h.log, h.businesses)))
}

func (h *Handler) businesses(w http.ResponseWriter, r *http.Request) error {
	ibge, err := strconv.Atoi(r.PathValue("ibge"))
	if err != nil || ibge < 1000000 || ibge > 9999999 {
		return httpx.ErrNotFound
	}
	c, err := h.svc.Lookup(r.Context(), ibge)
	if errors.Is(err, ErrBusy) {
		return errBusy
	}
	if err != nil {
		return err
	}
	if c == nil {
		httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "loading"})
		return nil
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ready", "elements": c.Elements, "fetchedAt": c.FetchedAt})
	return nil
}
