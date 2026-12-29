package signin

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// keyedLimiter is a rate limiter with one budget per key. The key is the
// caller's IP address, so one noisy caller cannot use up the budget of
// everybody else.
//
// It is kept in memory, which is right for a single small machine. It makes
// guessing invite codes and flooding the registration endpoint impractical;
// it is not a defence against a distributed attack, which belongs in front
// of the server.
type keyedLimiter struct {
	every rate.Limit
	burst int

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// maxBuckets bounds the memory the limiter can use. When it is reached, the
// buckets that have been idle long enough to be full again are dropped;
// dropping those changes nothing for their owners.
const maxBuckets = 10_000

func newKeyedLimiter(every rate.Limit, burst int) *keyedLimiter {
	return &keyedLimiter{every: every, burst: burst, buckets: make(map[string]*bucket)}
}

// allow reports whether the caller identified by key may make a request now.
func (l *keyedLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxBuckets {
			l.dropIdle(now)
		}
		b = &bucket{limiter: rate.NewLimiter(l.every, l.burst)}
		l.buckets[key] = b
	}
	b.lastSeen = now
	return b.limiter.AllowN(now, 1)
}

// dropIdle removes buckets that have not been used for long enough to have
// refilled completely. The caller holds the lock.
func (l *keyedLimiter) dropIdle(now time.Time) {
	// Time for an empty bucket to fill up again.
	refill := time.Duration(float64(l.burst) / float64(l.every) * float64(time.Second))
	for key, b := range l.buckets {
		if now.Sub(b.lastSeen) > refill {
			delete(l.buckets, key)
		}
	}
	// If every bucket is busy the map stays over the limit. Start again
	// rather than grow without bound: the cost is that active callers get a
	// fresh budget once.
	if len(l.buckets) >= maxBuckets {
		l.buckets = make(map[string]*bucket)
	}
}
