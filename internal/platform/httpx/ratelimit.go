package httpx

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limiter is a keyed token bucket (per IP, per e-mail, …) held in memory.
// Good for a single instance; move to Redis when the API runs replicated.
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	every   rate.Limit
	burst   int
}

type bucket struct {
	lim  *rate.Limiter
	seen time.Time
}

// NewLimiter allows `burst` requests at once and refills one every `per`.
func NewLimiter(per time.Duration, burst int) *Limiter {
	l := &Limiter{buckets: map[string]*bucket{}, every: rate.Every(per), burst: burst}
	go l.sweep()
	return l
}

func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{lim: rate.NewLimiter(l.every, l.burst)}
		l.buckets[key] = b
	}
	b.seen = time.Now()
	return b.lim.Allow()
}

func (l *Limiter) sweep() {
	for range time.Tick(5 * time.Minute) {
		l.mu.Lock()
		for k, b := range l.buckets {
			if time.Since(b.seen) > 15*time.Minute {
				delete(l.buckets, k)
			}
		}
		l.mu.Unlock()
	}
}
