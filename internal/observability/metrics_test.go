package observability

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetricsExposition(t *testing.T) {
	m := NewMetrics()
	m.Observe(http.MethodGet, http.StatusOK, "local", 128, 5*time.Millisecond)
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, want := range []string{
		"luxi_http_requests_total{method=\"GET\",status=\"200\",backend=\"local\"} 1",
		"luxi_http_request_duration_seconds_count{method=\"GET\",status=\"200\"} 1",
		"luxi_http_response_bytes_total{method=\"GET\",backend=\"local\"} 128",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, body)
		}
	}
}
