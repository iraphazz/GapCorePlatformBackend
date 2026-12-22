package world

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memStore struct {
	mu   sync.Mutex
	data map[int]*Cached
}

func (m *memStore) Get(_ context.Context, ibge int) (*Cached, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[ibge], nil
}

func (m *memStore) Put(_ context.Context, ibge int, e json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[ibge] = &Cached{Elements: e, FetchedAt: time.Now()}
	return nil
}

type fakeFetcher struct {
	calls atomic.Int32
	gate  chan struct{}
	err   error
}

func (f *fakeFetcher) Fetch(context.Context, int) (json.RawMessage, error) {
	f.calls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	if f.err != nil {
		return nil, f.err
	}
	return json.RawMessage(`[{"id":1}]`), nil
}

func newService(f Fetcher) (*Service, *memStore) {
	st := &memStore{data: map[int]*Cached{}}
	s := NewService(st, f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.retryPause, s.warmPause = 0, 0
	return s, st
}

// waitDone waits for the running fetch of a city.
func waitDone(s *Service, ibge int) {
	s.mu.Lock()
	done := s.running[ibge]
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

func TestLookupFetchesOnceThenServesSaved(t *testing.T) {
	f := &fakeFetcher{gate: make(chan struct{})}
	s, _ := newService(f)
	ctx := context.Background()
	for range 3 { // several people on the same city
		if c, err := s.Lookup(ctx, 3509502); c != nil || err != nil {
			t.Fatalf("want loading, got %v %v", c, err)
		}
	}
	close(f.gate)
	waitDone(s, 3509502)
	c, err := s.Lookup(ctx, 3509502)
	if err != nil || c == nil {
		t.Fatalf("want saved list, got %v %v", c, err)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("fetched %d times", n)
	}
}

func TestLookupReportsFailureOnceThenRetries(t *testing.T) {
	f := &fakeFetcher{err: ErrBusy}
	s, _ := newService(f)
	ctx := context.Background()
	s.Lookup(ctx, 1)
	waitDone(s, 1)
	if _, err := s.Lookup(ctx, 1); !errors.Is(err, ErrBusy) {
		t.Fatalf("want busy, got %v", err)
	}
	if c, err := s.Lookup(ctx, 1); c != nil || err != nil {
		t.Fatalf("want a new try, got %v %v", c, err)
	}
	waitDone(s, 1)
	if n := f.calls.Load(); n != 4 { // two searches, two attempts each
		t.Fatalf("fetched %d times", n)
	}
}

func TestWarmWaitsForPeopleSearching(t *testing.T) {
	f := &fakeFetcher{gate: make(chan struct{})}
	s, _ := newService(f)
	s.Lookup(context.Background(), 1)
	for f.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	done := make(chan struct{})
	go func() { s.Warm(context.Background(), []int{2}); close(done) }()
	time.Sleep(20 * time.Millisecond)
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("warm-up didn't wait: %d fetches", n)
	}
	close(f.gate)
	<-done
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("fetched %d times", n)
	}
}

func TestIsEmptyAcceptsFormatting(t *testing.T) {
	for _, in := range []string{`[]`, "[\n\n\n  ]"} {
		if !isEmpty(json.RawMessage(in)) {
			t.Fatalf("%q should be empty", in)
		}
	}
	if isEmpty(json.RawMessage(`[{"id":1}]`)) {
		t.Fatal("a list with items isn't empty")
	}
}

func TestStaleServesSavedAndRefreshes(t *testing.T) {
	f := &fakeFetcher{}
	s, st := newService(f)
	st.data[7] = &Cached{Elements: json.RawMessage(`[{"id":0}]`), FetchedAt: time.Now().Add(-maxAge - time.Hour)}
	c, err := s.Lookup(context.Background(), 7)
	if err != nil || string(c.Elements) != `[{"id":0}]` {
		t.Fatalf("want the old list right away, got %v %v", c, err)
	}
	waitDone(s, 7)
	if got, _ := st.Get(context.Background(), 7); string(got.Elements) != `[{"id":1}]` {
		t.Fatalf("not refreshed: %s", got.Elements)
	}
}

func TestEmptyCityExpiresSooner(t *testing.T) {
	now := time.Now()
	old := now.Add(-2 * maxAgeEmpty)
	if !stale(&Cached{Elements: json.RawMessage(`[]`), FetchedAt: old}, now) {
		t.Fatal("empty list should be stale")
	}
	if stale(&Cached{Elements: json.RawMessage(`[{"id":1}]`), FetchedAt: old}, now) {
		t.Fatal("full list should still be fresh")
	}
}

func TestWarmSkipsSaved(t *testing.T) {
	f := &fakeFetcher{}
	s, st := newService(f)
	st.data[1] = &Cached{Elements: json.RawMessage(`[{"id":0}]`), FetchedAt: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Warm(ctx, []int{1, 2}); close(done) }()
	for f.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("fetched %d times", n)
	}
}

func server(t *testing.T, fn http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	return srv.URL
}

func overpass(endpoints ...string) *Overpass {
	return &Overpass{Endpoints: endpoints, Client: http.DefaultClient, Timeout: 5 * time.Second}
}

func TestFetchFirstGoodAnswerWins(t *testing.T) {
	// Only ends when the winner cancels the others.
	hung := server(t, func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // the server only watches the client after the body
		<-r.Context().Done()
	})
	down := server(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGatewayTimeout) })
	good := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() != "GapCorePlatform/1.0" {
			w.WriteHeader(http.StatusNotAcceptable)
			return
		}
		io.WriteString(w, `{"elements":[{"id":9}]}`)
	})
	got, err := overpass(hung, down, good).Fetch(context.Background(), 1)
	if err != nil || string(got) != `[{"id":9}]` {
		t.Fatalf("got %s %v", got, err)
	}
}

func TestFetchPrefersResultsOverEmpty(t *testing.T) {
	empty := server(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"elements":[]}`) })
	slow := server(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		io.WriteString(w, `{"elements":[{"id":9}]}`)
	})
	got, err := overpass(empty, slow).Fetch(context.Background(), 1)
	if err != nil || string(got) != `[{"id":9}]` {
		t.Fatalf("got %s %v", got, err)
	}
}

func TestFetchEmptyIsAValidAnswer(t *testing.T) {
	empty := server(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"elements":[]}`) })
	down := server(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	got, err := overpass(empty, down).Fetch(context.Background(), 1)
	if err != nil || string(got) != `[]` {
		t.Fatalf("got %s %v", got, err)
	}
}

func TestFetchIgnoresIncompleteAnswers(t *testing.T) {
	cut := server(t, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"elements":[{"id":1}],"remark":"runtime error: Query timed out"}`)
	})
	if _, err := overpass(cut).Fetch(context.Background(), 1); !errors.Is(err, ErrBusy) {
		t.Fatalf("want busy, got %v", err)
	}
}
