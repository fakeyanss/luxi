// Package observability owns the single audit surface of the gateway.
package observability

import (
	"time"

	"github.com/rs/zerolog"
)

// AccessLogger writes one structured record per request.
type AccessLogger struct {
	log zerolog.Logger
}

// Fields is the fixed access-log schema from the design document.
type Fields struct {
	RequestID      string
	Identity       string
	Method         string
	Bucket         string
	Key            string
	Status         int
	Bytes          int64
	Duration       time.Duration
	Backend        string
	UpstreamStatus int
}

// NewAccessLogger builds an access logger from the configured logger.
func NewAccessLogger(l zerolog.Logger) *AccessLogger {
	return &AccessLogger{log: l.With().Str("component", "access").Logger()}
}

// Log emits one access record.
func (a *AccessLogger) Log(f Fields) {
	e := a.log.Info().
		Str("req_id", f.RequestID).
		Str("identity", f.Identity).
		Str("method", f.Method).
		Str("bucket", f.Bucket).
		Str("key", f.Key).
		Int("status", f.Status).
		Int64("bytes", f.Bytes).
		Dur("duration", f.Duration).
		Str("backend", f.Backend)
	if f.UpstreamStatus > 0 {
		e = e.Int("upstream_status", f.UpstreamStatus)
	}
	e.Msg("s3 request")
}
