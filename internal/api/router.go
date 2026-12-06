// Package api implements the S3 protocol surface. It is the only layer that
// knows about HTTP, XML and SigV4 header semantics.
package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/pprof"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fakeyanss/luxi/internal/auth"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/observability"
	"github.com/fakeyanss/luxi/internal/routing"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

// Dependencies are the components the API layer needs.
type Dependencies struct {
	Config    *config.Config
	Resolver  *routing.Resolver
	Auth      *auth.Verifier
	AccessLog *observability.AccessLogger
	Metrics   *observability.Metrics
	Version   string
}

// Handler is the root HTTP handler. Dependencies are held behind an atomic
// pointer so SIGHUP can swap a fully rebuilt configuration without racing
// in-flight requests.
type Handler struct {
	depsPtr atomic.Pointer[Dependencies]
	limits  *limiterStore
}

// NewHandler builds the root HTTP handler.
func NewHandler(deps Dependencies) *Handler {
	h := &Handler{limits: newLimiterStore()}
	h.depsPtr.Store(&deps)
	return h
}

// Update atomically replaces the dependencies used by new requests.
func (h *Handler) Update(deps Dependencies) {
	h.depsPtr.Store(&deps)
}

func (h *Handler) current() *Dependencies {
	return h.depsPtr.Load()
}

type ctxKey int

const (
	requestIDKey ctxKey = iota
	stateKey
)

type requestState struct {
	principal      auth.Principal
	bucket         string
	key            string
	backend        string
	upstreamStatus int
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	deps := h.current()
	rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
	reqID := r.Header.Get("X-Amz-Request-Id")
	if reqID == "" {
		reqID = uuid.NewString()
	}
	rec.Header().Set("X-Amz-Request-Id", reqID)
	rec.Header().Set("X-Request-Id", reqID)
	state := &requestState{}
	ctx := context.WithValue(r.Context(), requestIDKey, reqID)
	ctx = context.WithValue(ctx, stateKey, state)
	r = r.WithContext(ctx)
	start := time.Now()

	defer func() {
		elapsed := time.Since(start)
		if p := recover(); p != nil {
			log.Error().Str("req_id", reqID).Str("panic", fmt.Sprint(p)).Str("stack", string(debug.Stack())).Msg("recovered panic in api")
			if !rec.wrote {
				writeError(rec, r, contracts.InternalError("we encountered an internal error, please try again"))
			}
		}
		if deps.AccessLog != nil {
			deps.AccessLog.Log(observability.Fields{
				RequestID:      reqID,
				Identity:       state.principal.AccessKey,
				Method:         r.Method,
				Bucket:         state.bucket,
				Key:            state.key,
				Status:         rec.status,
				Bytes:          rec.bytes,
				Duration:       elapsed,
				Backend:        state.backend,
				UpstreamStatus: state.upstreamStatus,
			})
		}
		if deps.Metrics != nil && !isOperationalPath(r.URL.Path) {
			deps.Metrics.Observe(r.Method, rec.status, state.backend, rec.bytes, elapsed)
		}
	}()

	switch {
	case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
		writeText(rec, http.StatusOK, "ok\n")
		return
	case r.URL.Path == "/version" && r.Method == http.MethodGet:
		writeText(rec, http.StatusOK, deps.Version+"\n")
		return
	case deps.Config.Server.MetricsEnabled && r.URL.Path == "/metrics" && r.Method == http.MethodGet:
		deps.Metrics.Handler().ServeHTTP(rec, r)
		return
	case deps.Config.Server.PprofEnabled && strings.HasPrefix(r.URL.Path, "/debug/pprof/"):
		servePprof(rec, r)
		return
	}

	if serr := h.checkRateLimit(r); serr != nil {
		rec.Header().Set("Retry-After", "1")
		writeError(rec, r, serr)
		return
	}

	// POST Object authenticates with a signed policy inside the form, so it
	// has to be routed before header SigV4 verification.
	if isPostObjectForm(r) {
		h.servePostObject(rec, r, state)
		return
	}

	authResult, serr := h.current().Auth.Verify(r)
	if serr != nil {
		writeError(rec, r, serr)
		return
	}
	state.principal = authResult.Principal
	r.Body = authResult.Body

	if serr := h.dispatch(rec, r, state); serr != nil {
		writeError(rec, r, serr)
	}
}

func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request, state *requestState) *contracts.S3Error {
	bucket, escapedKey, virtual, serr := requestScope(r, h.current().Config.Server.VirtualHostDomains)
	if serr != nil {
		return serr
	}
	if virtual {
		if escapedKey == "" {
			return h.handleBucket(w, r, state, bucket)
		}
		return h.handleObject(w, r, state, bucket, escapedKey)
	}
	if bucket == "" {
		if r.Method != http.MethodGet {
			return contracts.NotImplemented("method is not supported on the service root")
		}
		return h.listBuckets(w, r, state)
	}
	if escapedKey == "" {
		return h.handleBucket(w, r, state, bucket)
	}
	return h.handleObject(w, r, state, bucket, escapedKey)
}

func (h *Handler) resolve(bucket string, state *requestState, write bool) (routing.Target, *contracts.S3Error) {
	var (
		target routing.Target
		serr   *contracts.S3Error
	)
	if write {
		target, serr = h.current().Resolver.ResolveForWrite(bucket)
	} else {
		target, serr = h.current().Resolver.Resolve(bucket)
	}
	if serr != nil {
		return target, serr
	}
	state.bucket = bucket
	state.backend = target.BackendName
	return target, nil
}

func requestIDFrom(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDKey).(string); ok {
		return v
	}
	return ""
}

func stateFrom(ctx context.Context) *requestState {
	if v, ok := ctx.Value(stateKey).(*requestState); ok {
		return v
	}
	return &requestState{}
}

func isOperationalPath(path string) bool {
	return path == "/healthz" || path == "/version" || path == "/metrics" || strings.HasPrefix(path, "/debug/pprof/")
}

func servePprof(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch path {
	case "/debug/pprof/":
		pprof.Index(w, r)
	case "/debug/pprof/cmdline":
		pprof.Cmdline(w, r)
	case "/debug/pprof/profile":
		pprof.Profile(w, r)
	case "/debug/pprof/symbol":
		pprof.Symbol(w, r)
	case "/debug/pprof/trace":
		pprof.Trace(w, r)
	default:
		pprof.Handler(strings.TrimPrefix(path, "/debug/pprof/")).ServeHTTP(w, r)
	}
}

// responseRecorder captures status and byte count for the access log while
// preserving streaming writes and Flush support.
type responseRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
}

func (rw *responseRecorder) WriteHeader(code int) {
	if rw.wrote {
		return
	}
	rw.status = code
	rw.wrote = true
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseRecorder) Write(p []byte) (int, error) {
	if !rw.wrote {
		rw.WriteHeader(http.StatusOK)
	}
	n, err := rw.ResponseWriter.Write(p)
	rw.bytes += int64(n)
	return n, err
}

func (rw *responseRecorder) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
