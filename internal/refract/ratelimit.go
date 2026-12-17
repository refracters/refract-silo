package refract

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Refract allows each credential 120 requests a minute in a fixed window
// (https://getrefract.app/developers/rate-limits). The limiter keeps a
// credential under that: a burst of DefaultBurst, then DefaultPerMinute -
// DefaultBurst spread over the minute, so no 60-second window can hold more
// than the quota. It also stops when Refract's RateLimit header says the
// window is spent.
const (
	DefaultPerMinute = 120
	DefaultBurst     = 10
)

// Limiter is a token bucket for one credential.
type Limiter struct {
	mu       sync.Mutex
	rate     float64 // tokens per second
	burst    float64
	tokens   float64
	last     time.Time
	blocked  time.Time
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error
	lastUsed time.Time
}

// NewLimiter returns a limiter allowing perMinute requests a minute with the
// given burst. now and sleep may be nil.
func NewLimiter(perMinute, burst int, now func() time.Time, sleep func(context.Context, time.Duration) error) *Limiter {
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = SleepContext
	}
	if burst < 1 {
		burst = 1
	}
	steady := perMinute - burst
	if steady < 1 {
		steady = 1
	}
	return &Limiter{
		rate:   float64(steady) / 60,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   now(),
		now:    now,
		sleep:  sleep,
	}
}

// Wait blocks until a request may be sent, or ctx ends.
func (l *Limiter) Wait(ctx context.Context) error {
	for {
		l.mu.Lock()
		now := l.now()
		l.lastUsed = now
		if now.Before(l.blocked) {
			wait := l.blocked.Sub(now)
			l.mu.Unlock()
			if err := l.sleep(ctx, wait); err != nil {
				return err
			}
			continue
		}
		elapsed := now.Sub(l.last).Seconds()
		if elapsed > 0 {
			l.tokens = min(l.burst, l.tokens+elapsed*l.rate)
			l.last = now
		}
		if l.tokens >= 1 {
			l.tokens--
			l.mu.Unlock()
			return nil
		}
		wait := time.Duration((1 - l.tokens) / l.rate * float64(time.Second))
		l.mu.Unlock()
		if err := l.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// BlockFor stops every request for d, as after a 429.
func (l *Limiter) BlockFor(d time.Duration) {
	if d <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	until := l.now().Add(d)
	if until.After(l.blocked) {
		l.blocked = until
	}
}

var rateLimitHeader = regexp.MustCompile(`(?:^|;)\s*r=(\d+)\s*;\s*t=(\d+)`)

// Observe reads Refract's RateLimit header ("api-v1";r=118;t=42): when no
// request is left in the window, it blocks until the window resets.
func (l *Limiter) Observe(header http.Header) {
	match := rateLimitHeader.FindStringSubmatch(header.Get("RateLimit"))
	if match == nil {
		return
	}
	remaining, err1 := strconv.Atoi(match[1])
	reset, err2 := strconv.Atoi(match[2])
	if err1 != nil || err2 != nil || remaining > 0 {
		return
	}
	l.BlockFor(time.Duration(reset) * time.Second)
}

// LimiterRegistry keeps one limiter per credential, at most max of them; the
// least recently used goes first.
type LimiterRegistry struct {
	mu       sync.Mutex
	limiters map[string]*Limiter
	max      int
	new      func() *Limiter
}

// NewLimiterRegistry returns a registry that builds limiters with newLimiter.
func NewLimiterRegistry(max int, newLimiter func() *Limiter) *LimiterRegistry {
	if max < 1 {
		max = 1
	}
	return &LimiterRegistry{limiters: make(map[string]*Limiter), max: max, new: newLimiter}
}

// For returns the limiter of key, creating it when needed.
func (r *LimiterRegistry) For(key string) *Limiter {
	r.mu.Lock()
	defer r.mu.Unlock()
	if limiter, ok := r.limiters[key]; ok {
		return limiter
	}
	if len(r.limiters) >= r.max {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, limiter := range r.limiters {
			limiter.mu.Lock()
			used := limiter.lastUsed
			limiter.mu.Unlock()
			if first || used.Before(oldest) {
				oldestKey, oldest, first = k, used, false
			}
		}
		delete(r.limiters, oldestKey)
	}
	limiter := r.new()
	r.limiters[key] = limiter
	return limiter
}

// Len reports how many limiters the registry holds.
func (r *LimiterRegistry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.limiters)
}

// SleepContext waits for d or until ctx ends.
func SleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
