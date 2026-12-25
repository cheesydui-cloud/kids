package cellgw

import (
	"net"
	"sync"
	"time"
)

// sourceRateLimiter is a per-key token bucket (audit L1: the gateway
// had no rate limiting at all, so one runaway app — or a stranger
// sharing the carrier NAT segment — could hammer the DoT listener and
// the takeover proxy unbounded). Buckets refill continuously; a key
// that goes idle long enough for its bucket to refill completely is
// indistinguishable from a fresh key, so idle keys are pruned to keep
// the map bounded.
type sourceRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
	rate    float64 // tokens per second
	burst   float64 // bucket capacity
	maxKeys int
	now     func() time.Time
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newSourceRateLimiter(perSec, burst, maxKeys int) *sourceRateLimiter {
	if perSec <= 0 || burst <= 0 {
		return nil // disabled
	}
	if maxKeys <= 0 {
		maxKeys = 8192
	}
	return &sourceRateLimiter{
		buckets: map[string]*tokenBucket{},
		rate:    float64(perSec),
		burst:   float64(burst),
		maxKeys: maxKeys,
		now:     time.Now,
	}
}

// Allow consumes one token for ip. A nil limiter allows everything.
func (l *sourceRateLimiter) Allow(ip net.IP) bool {
	if l == nil || ip == nil {
		return true
	}
	key := ip.String()
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxKeys {
			l.pruneLocked(now)
			if len(l.buckets) >= l.maxKeys {
				return false // full of active keys: fail closed, not open
			}
		}
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// pruneLocked drops buckets that have fully refilled (idle sources).
func (l *sourceRateLimiter) pruneLocked(now time.Time) {
	for k, b := range l.buckets {
		refill := b.tokens + now.Sub(b.last).Seconds()*l.rate
		if refill >= l.burst {
			delete(l.buckets, k)
		}
	}
}
