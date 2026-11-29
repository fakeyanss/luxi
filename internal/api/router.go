// Package api implements the S3 protocol surface. It is the only layer that
// knows about HTTP, XML and SigV4 header semantics.
package api

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/auth"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/domain"
	"github.com/fakeyanss/luxi/internal/namespace"
	"github.com/fakeyanss/luxi/internal/observability"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

// Dependencies are the components the API layer needs.
type Dependencies struct {
	Config    *config.Config
	Resolver  *namespace.Resolver
	Auth      *auth.Verifier
	AccessLog *observability.AccessLogger
	Version   string
}

type handler struct {
	deps Dependencies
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

// NewHandler builds the root HTTP handler.
func NewHandler(deps Dependencies) http.Handler {
	return &handler{deps: deps}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		if p := recover(); p != nil {
			log.Error().Str("req_id", reqID).Str("panic", fmt.Sprint(p)).Str("stack", string(debug.Stack())).Msg("recovered panic in api")
			if !rec.wrote {
				writeError(rec, r, domain.InternalError("we encountered an internal error, please try again"))
			}
		}
		if h.deps.AccessLog != nil {
			h.deps.AccessLog.Log(observability.Fields{
				RequestID:      reqID,
				Identity:       state.principal.AccessKey,
				Method:         r.Method,
				Bucket:         state.bucket,
				Key:            state.key,
				Status:         rec.status,
				Bytes:          rec.bytes,
				Duration:       time.Since(start),
				Backend:        state.backend,
				UpstreamStatus: state.upstreamStatus,
			})
		}
	}()

	switch {
	case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
		writeText(rec, http.StatusOK, "ok\n")
		return
	case r.URL.Path == "/version" && r.Method == http.MethodGet:
		writeText(rec, http.StatusOK, h.deps.Version+"\n")
		return
	}

	authResult, serr := h.deps.Auth.Verify(r)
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

func (h *handler) dispatch(w http.ResponseWriter, r *http.Request, state *requestState) *domain.S3Error {
	escaped := r.URL.EscapedPath()
	if escaped == "" || escaped == "/" {
		if r.Method != http.MethodGet {
			return domain.NotImplemented("method is not supported on the service root")
		}
		return h.listBuckets(w, r, state)
	}
	rest := strings.TrimPrefix(escaped, "/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 1 || parts[1] == "" {
		return h.handleBucket(w, r, state, parts[0])
	}
	return h.handleObject(w, r, state, parts[0], parts[1])
}

func (h *handler) resolve(bucket string, state *requestState, write bool) (namespace.Target, *domain.S3Error) {
	var (
		target namespace.Target
		serr   *domain.S3Error
	)
	if write {
		target, serr = h.deps.Resolver.ResolveForWrite(bucket)
	} else {
		target, serr = h.deps.Resolver.Resolve(bucket)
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
