package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
)

const maxPostFieldSize = 64 << 10

// isPostObjectForm reports whether the request is a browser-style POST Object
// upload. Such a request carries its authorization in the form fields, so it
// must be routed before header SigV4 verification.
func isPostObjectForm(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	return strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data")
}

// servePostObject implements the S3 POST Object API: the policy is verified
// first, then the file part is streamed straight into the normal PutObject
// path. No backend needs to know about forms.
func (h *Handler) servePostObject(w http.ResponseWriter, r *http.Request, state *requestState) {
	if serr := h.postObject(w, r, state); serr != nil {
		writeError(w, r, serr)
	}
}

func (h *Handler) postObject(w http.ResponseWriter, r *http.Request, state *requestState) *contracts.S3Error {
	bucket, escapedKey, _, serr := requestScope(r, h.current().Config.Server.VirtualHostDomains)
	if serr != nil {
		return serr
	}
	if bucket == "" || escapedKey != "" {
		return contracts.InvalidArgument("POST Object must target a bucket")
	}

	reader, err := r.MultipartReader()
	if err != nil {
		return contracts.InvalidArgument("malformed multipart/form-data body")
	}
	fields := make(map[string]string)
	var file io.Reader
	var filename string
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return contracts.InvalidArgument("malformed multipart/form-data body")
		}
		name := strings.ToLower(part.FormName())
		if name == "file" {
			file = part
			filename = part.FileName()
			break
		}
		if name == "" {
			continue
		}
		if part.FileName() != "" {
			return contracts.InvalidArgument("only the file field may carry a filename")
		}
		if _, dup := fields[name]; dup {
			return contracts.InvalidArgument("POST form field " + name + " is repeated")
		}
		data, err := io.ReadAll(io.LimitReader(part, maxPostFieldSize+1))
		if err != nil {
			return contracts.InvalidArgument("unable to read the POST form field " + name)
		}
		if len(data) > maxPostFieldSize {
			return contracts.InvalidArgument("POST form field " + name + " is too large")
		}
		fields[name] = string(data)
	}
	if file == nil {
		return contracts.InvalidArgument("POST Object form is missing the file field")
	}

	for name := range fields {
		if strings.HasPrefix(name, "x-amz-server-side-encryption") {
			return contracts.NotImplemented("SSE form fields are not supported; use SSE-C headers with PUT")
		}
	}
	policy, serr := h.current().Auth.VerifyPost(fields, bucket, filename)
	if serr != nil {
		return serr
	}
	state.principal = policy.Principal
	if serr := checkBucketAccess(bucket, state); serr != nil {
		return serr
	}
	if policy.Key == "" {
		return contracts.InvalidArgument("POST Object form is missing the key field")
	}

	target, serr := h.resolve(bucket, state, true)
	if serr != nil {
		return serr
	}

	opts := putOptionsFromPostFields(fields)
	opts.ContentLength = 0
	limit := h.current().Config.Server.MaxBodySize
	if limit <= 0 {
		limit = -1
	}
	if policy.MaxSize >= 0 && (limit < 0 || policy.MaxSize < limit) {
		limit = policy.MaxSize
	}
	body := &limitedCountReader{inner: file, remaining: limit}
	var stream io.ReadCloser = io.NopCloser(body)
	if opts.ContentMD5 != "" {
		header := http.Header{}
		header.Set("Content-MD5", opts.ContentMD5)
		stream, serr = validatedBody(header, stream)
		if serr != nil {
			return serr
		}
	}
	info, err := target.Backend.PutObject(r.Context(), bucket, policy.Key, stream, opts)
	if err != nil {
		return contracts.MapError(err)
	}
	state.key = policy.Key
	if policy.MinSize > 0 && body.n < policy.MinSize {
		_ = target.Backend.DeleteObject(r.Context(), bucket, policy.Key)
		return contracts.NewS3Error("EntityTooSmall",
			fmt.Sprintf("uploaded object is smaller than the %d bytes required by the policy", policy.MinSize),
			http.StatusBadRequest)
	}

	location := objectLocation(r, bucket, policy.Key)
	w.Header().Set("ETag", info.ETag)
	w.Header().Set("Location", location)

	if redirect := fields["success_action_redirect"]; redirect != "" {
		if u, err := url.Parse(redirect); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			q := u.Query()
			q.Set("bucket", bucket)
			q.Set("key", policy.Key)
			q.Set("etag", info.ETag)
			u.RawQuery = q.Encode()
			w.Header().Set("Location", u.String())
			w.WriteHeader(http.StatusSeeOther)
			return nil
		}
	}
	switch fields["success_action_status"] {
	case "200":
		w.WriteHeader(http.StatusOK)
	case "201":
		writeXML(w, http.StatusCreated, postResponseXML{
			Location: location, Bucket: bucket, Key: policy.Key, ETag: info.ETag,
		})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
	return nil
}

func putOptionsFromPostFields(fields map[string]string) contracts.PutObjectOptions {
	meta := make(map[string]string)
	for name, value := range fields {
		if strings.HasPrefix(name, "x-amz-meta-") {
			meta[strings.TrimPrefix(name, "x-amz-meta-")] = value
		}
	}
	return contracts.PutObjectOptions{
		ContentType:  fields["content-type"],
		ContentMD5:   fields["content-md5"],
		UserMeta:     meta,
		StorageClass: fields["x-amz-storage-class"],
	}
}

func objectLocation(r *http.Request, bucket, key string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	}
	u := url.URL{Scheme: scheme, Host: r.Host, Path: "/" + bucket + "/" + key}
	return u.String()
}

// limitedCountReader enforces byte limits while recording how much the
// backend actually consumed.
type limitedCountReader struct {
	inner     io.Reader
	remaining int64
	n         int64
}

func (l *limitedCountReader) Read(p []byte) (int, error) {
	if l.remaining == 0 {
		return 0, contracts.NewS3Error("EntityTooLarge", "request body exceeds the configured limit", http.StatusRequestEntityTooLarge)
	}
	if l.remaining > 0 && int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.inner.Read(p)
	l.n += int64(n)
	if l.remaining > 0 {
		l.remaining -= int64(n)
	}
	return n, err
}
