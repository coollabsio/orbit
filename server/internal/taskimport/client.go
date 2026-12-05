package taskimport

import (
	"context"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// RateLimiter spaces requests interval apart; Pause pushes the next slot out for every caller.
type RateLimiter struct {
	interval time.Duration
	mu       sync.Mutex
	next     time.Time
}

// PerSecond: a requestsPerSecond that is not a positive number means no spacing.
func PerSecond(requestsPerSecond float64) *RateLimiter {
	var interval time.Duration
	if !math.IsInf(requestsPerSecond, 0) && !math.IsNaN(requestsPerSecond) && requestsPerSecond > 0 {
		interval = time.Duration(float64(time.Second) / requestsPerSecond)
	}
	return &RateLimiter{interval: interval, next: time.Now()}
}

// Acquire waits for the caller's slot. It returns early with ctx's error when ctx ends.
func (r *RateLimiter) Acquire(ctx context.Context) error {
	r.mu.Lock()
	slot := r.next
	if now := time.Now(); slot.Before(now) {
		slot = now
	}
	r.next = slot.Add(r.interval)
	r.mu.Unlock()
	return SleepUntil(ctx, slot)
}

// Waiting is the time until the next request may go.
func (r *RateLimiter) Waiting() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return max(time.Until(r.next), 0)
}

// Pause pushes the next slot to at least now + wait.
func (r *RateLimiter) Pause(wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if resume := time.Now().Add(wait); r.next.Before(resume) {
		r.next = resume
	}
}

// Sleep waits for d or until ctx ends (then it returns ctx's error).
func Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SleepUntil waits until at, or until ctx ends.
func SleepUntil(ctx context.Context, at time.Time) error { return Sleep(ctx, time.Until(at)) }

// Backoff is backoff: initial doubled per attempt after the first, at most max.
func Backoff(initial, maximum time.Duration, attempt uint32) time.Duration {
	exponent := min(max(int(attempt)-1, 0), 16)
	wait := initial * time.Duration(1<<exponent)
	if wait < initial || wait > maximum {
		return maximum
	}
	return wait
}

// ParseRetryAfter is parse_retry_after: a Retry-After number of seconds (fractions allowed, HTTP dates ignored).
func ParseRetryAfter(raw string) (time.Duration, bool) {
	seconds, err := strconv.ParseFloat(TrimSpace(raw), 64)
	if err != nil || math.IsInf(seconds, 0) || math.IsNaN(seconds) || seconds < 0 {
		return 0, false
	}
	return time.Duration(min(seconds, 86_400) * float64(time.Second)), true
}

// HTTPClient is the reqwest client of the importers' API clients: no redirects (they follow them by hand, so a
// key goes only where they allow), a 10 s connect timeout and timeout for the whole request.
func HTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       timeout,
	}
}
