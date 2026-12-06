package api

import (
	"net/http"
	"sync"
	"time"

	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// limiterStore keeps per-key token buckets in process memory. luxi is
// stateless by design, so limits are per instance and never coordinated
// through an external store: N instances each allow their configured share.
type limiterStore struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newLimiterStore() *limiterStore {
	return &limiterStore{buckets: make(map[string]*tokenBucket)}
}

// allow consumes one token for key. Unknown keys are created full, and rule
// changes take effect immediately without resetting accumulated tokens.
func (l *limiterStore) allow(key string, rule config.RateRule, now time.Time) bool {
	if rule.RPS <= 0 {
		return true
	}
	burst := float64(rule.Burst)
	if burst <= 0 {
		burst = rule.RPS
		if burst < 1 {
			burst = 1
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: burst, last: now}
		l.buckets[key] = b
	}
	b.rate, b.burst = rule.RPS, burst
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// checkRateLimit applies the global, per-bucket and per-backend rules. All
// matching rules must allow the request.
func (h *Handler) checkRateLimit(r *http.Request) *contracts.S3Error {
	cfg := h.current().Config.Server.RateLimit
	if !cfg.Enabled() {
		return nil
	}
	bucket, _, _, _ := requestScope(r, h.current().Config.Server.VirtualHostDomains)
	backend := ""
	if bucket != "" {
		if target, serr := h.current().Resolver.Resolve(bucket); serr == nil {
			backend = target.BackendName
		}
	}
	now := time.Now()
	if !h.limits.allow("global", cfg.Global, now) {
		return slowDown()
	}
	if rule, ok := cfg.Buckets[bucket]; ok && !h.limits.allow("bucket:"+bucket, rule, now) {
		return slowDown()
	}
	if rule, ok := cfg.Backends[backend]; ok && !h.limits.allow("backend:"+backend, rule, now) {
		return slowDown()
	}
	return nil
}

func slowDown() *contracts.S3Error {
	return contracts.NewS3Error("SlowDown", "please reduce your request rate", http.StatusServiceUnavailable)
}
