package api

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"

	"github.com/fakeyanss/luxi/internal/contracts"
)

func writeXML(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/xml")
	raw, err := xml.Marshal(body)
	if err != nil {
		writeError(w, nil, contracts.InternalError("failed to encode response"))
		return
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, xml.Header)
	_, _ = w.Write(raw)
}

func writeText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

func writeError(w http.ResponseWriter, r *http.Request, serr *contracts.S3Error) {
	if serr == nil {
		return
	}
	copied := *serr // copy so shared sentinels are never mutated
	serr = &copied
	serr.RequestID = ""
	if r != nil {
		serr.RequestID = requestIDFrom(r.Context())
		serr.Resource = r.URL.Path
	}
	if serr.Status == http.StatusNotModified {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeXML(w, serr.Status, errorXML{
		Code:      serr.Code,
		Message:   serr.Message,
		Resource:  serr.Resource,
		RequestID: serr.RequestID,
	})
}

// limitedReadCloser enforces the configured maximum body size and reports a
// protocol error instead of leaking an internal error to the client. Size
// exposes the decoded payload length to streaming backends that can use it to
// set Content-Length without buffering the request.
type limitedReadCloser struct {
	inner     io.ReadCloser
	remaining int64
	max       int64
	size      int64
}

// limitBody optionally records the decoded payload length. A negative or
// omitted length means the client did not declare one.
func limitBody(body io.ReadCloser, max int64, known ...int64) io.ReadCloser {
	if max <= 0 || body == nil {
		return body
	}
	size := int64(-1)
	if len(known) > 0 {
		size = known[0]
	}
	return &limitedReadCloser{inner: body, remaining: max, max: max, size: size}
}

func (l *limitedReadCloser) Size() int64 { return l.size }

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, contracts.NewS3Error("EntityTooLarge", fmt.Sprintf("request body exceeds %d bytes", l.max), http.StatusRequestEntityTooLarge)
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.inner.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func (l *limitedReadCloser) Close() error { return l.inner.Close() }
