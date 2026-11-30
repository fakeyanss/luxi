// Package observability contains gateway-level metrics and access logging.
package observability

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Metrics is a small Prometheus-compatible collector. It deliberately avoids
// external dependencies and high-cardinality labels: bucket and key are never
// part of a metric label.
type Metrics struct {
	mu       sync.Mutex
	requests map[metricKey]uint64
	duration map[methodStatus]durationValue
	bytes    map[methodBackend]uint64
}

type metricKey struct {
	Method  string
	Status  string
	Backend string
}

type methodStatus struct {
	Method string
	Status string
}

type methodBackend struct {
	Method  string
	Backend string
}

type durationValue struct {
	Count uint64
	Sum   float64
}

// NewMetrics returns an empty collector.
func NewMetrics() *Metrics {
	return &Metrics{
		requests: make(map[metricKey]uint64),
		duration: make(map[methodStatus]durationValue),
		bytes:    make(map[methodBackend]uint64),
	}
}

// Observe records one completed request.
func (m *Metrics) Observe(method string, status int, backend string, responseBytes int64, elapsed time.Duration) {
	if m == nil {
		return
	}
	if backend == "" {
		backend = "none"
	}
	statusLabel := strconv.Itoa(status)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[metricKey{Method: method, Status: statusLabel, Backend: backend}]++
	key := methodStatus{Method: method, Status: statusLabel}
	v := m.duration[key]
	v.Count++
	v.Sum += elapsed.Seconds()
	m.duration[key] = v
	if responseBytes > 0 {
		m.bytes[methodBackend{Method: method, Backend: backend}] += uint64(responseBytes)
	}
}

// Handler serves metrics in the Prometheus text exposition format.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if m == nil {
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		writeRequestMetrics(w, m.requests)
		writeDurationMetrics(w, m.duration)
		writeByteMetrics(w, m.bytes)
	})
}

func writeRequestMetrics(w io.Writer, values map[metricKey]uint64) {
	_, _ = fmt.Fprintln(w, "# HELP luxi_http_requests_total Total HTTP requests handled by the gateway.")
	_, _ = fmt.Fprintln(w, "# TYPE luxi_http_requests_total counter")
	for _, k := range sortedMetricKeys(values) {
		_, _ = fmt.Fprintf(w, "luxi_http_requests_total{method=%s,status=%s,backend=%s} %d\n",
			label(k.Method), label(k.Status), label(k.Backend), values[k])
	}
}

func writeDurationMetrics(w io.Writer, values map[methodStatus]durationValue) {
	_, _ = fmt.Fprintln(w, "# HELP luxi_http_request_duration_seconds HTTP request latency in seconds.")
	_, _ = fmt.Fprintln(w, "# TYPE luxi_http_request_duration_seconds summary")
	keys := make([]methodStatus, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Method != keys[j].Method {
			return keys[i].Method < keys[j].Method
		}
		return keys[i].Status < keys[j].Status
	})
	for _, k := range keys {
		v := values[k]
		_, _ = fmt.Fprintf(w, "luxi_http_request_duration_seconds_sum{method=%s,status=%s} %g\n", label(k.Method), label(k.Status), v.Sum)
		_, _ = fmt.Fprintf(w, "luxi_http_request_duration_seconds_count{method=%s,status=%s} %d\n", label(k.Method), label(k.Status), v.Count)
	}
}

func writeByteMetrics(w io.Writer, values map[methodBackend]uint64) {
	_, _ = fmt.Fprintln(w, "# HELP luxi_http_response_bytes_total Total bytes written in HTTP responses.")
	_, _ = fmt.Fprintln(w, "# TYPE luxi_http_response_bytes_total counter")
	keys := make([]methodBackend, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Method != keys[j].Method {
			return keys[i].Method < keys[j].Method
		}
		return keys[i].Backend < keys[j].Backend
	})
	for _, k := range keys {
		_, _ = fmt.Fprintf(w, "luxi_http_response_bytes_total{method=%s,backend=%s} %d\n", label(k.Method), label(k.Backend), values[k])
	}
}

func sortedMetricKeys(values map[metricKey]uint64) []metricKey {
	keys := make([]metricKey, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Method != keys[j].Method {
			return keys[i].Method < keys[j].Method
		}
		if keys[i].Status != keys[j].Status {
			return keys[i].Status < keys[j].Status
		}
		return keys[i].Backend < keys[j].Backend
	})
	return keys
}

func label(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return `"` + value + `"`
}
