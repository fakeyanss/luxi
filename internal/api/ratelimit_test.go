package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fakeyanss/luxi/internal/config"
)

func TestLimiterStoreRefills(t *testing.T) {
	l := newLimiterStore()
	rule := config.RateRule{RPS: 1, Burst: 2}
	now := time.Now()
	if !l.allow("k", rule, now) || !l.allow("k", rule, now) {
		t.Fatal("burst tokens were not available")
	}
	if l.allow("k", rule, now) {
		t.Fatal("bucket allowed more than its burst")
	}
	if !l.allow("k", rule, now.Add(1100*time.Millisecond)) {
		t.Fatal("bucket did not refill after one second")
	}
	if !l.allow("other", rule, now) {
		t.Fatal("keys must be independent")
	}
}

func TestRateLimitReturnsSlowDown(t *testing.T) {
	srv := newTestServerWith(t, func(c *config.Config) {
		c.Server.RateLimit = config.RateLimitConfig{
			Global: config.RateRule{RPS: 1, Burst: 1},
		}
	})
	defer srv.Close()
	client := srv.Client()

	status, _, _ := request(t, client, http.MethodGet, srv.URL+"/", "", nil)
	if status != http.StatusOK {
		t.Fatalf("first request = %d", status)
	}
	status, body, headers := request(t, client, http.MethodGet, srv.URL+"/", "", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("second request = %d %s", status, body)
	}
	if !strings.Contains(body, "SlowDown") {
		t.Fatalf("slow down body = %s", body)
	}
	if headers.Get("Retry-After") == "" {
		t.Fatal("503 response is missing Retry-After")
	}
}
