package api

import (
	"crypto/cipher"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/routing"
)

func (h *Handler) handleObject(w http.ResponseWriter, r *http.Request, state *requestState, escapedBucket, escapedKey string) *contracts.S3Error {
	bucket, serr := decodeBucket(escapedBucket)
	if serr != nil {
		return serr
	}
	key, err := contracts.ParseKey(escapedKey)
	if err != nil {
		return contracts.MapError(err)
	}
	if serr := checkBucketAccess(bucket, state); serr != nil {
		return serr
	}
	q := r.URL.Query()
	if serr := rejectUnsupportedObjectSubresource(r.Method, q); serr != nil {
		return serr
	}
	write := r.Method == http.MethodPut || r.Method == http.MethodDelete || r.Method == http.MethodPost
	target, serr := h.resolve(bucket, state, write)
	if serr != nil {
		return serr
	}
	uploadID := q.Get("uploadId")

	switch r.Method {
	case http.MethodGet:
		if uploadID != "" {
			return h.listParts(w, r, state, target, bucket, key, uploadID)
		}
		return h.getObject(w, r, state, target, bucket, key)
	case http.MethodHead:
		return h.headObject(w, r, state, target, bucket, key)
	case http.MethodPut:
		if uploadID != "" {
			if r.Header.Get("x-amz-copy-source") != "" {
				return h.uploadPartCopy(w, r, state, target, bucket, key, uploadID, q)
			}
			return h.uploadPart(w, r, state, target, bucket, key, uploadID, q)
		}
		if r.Header.Get("x-amz-copy-source") != "" {
			return h.copyObject(w, r, state, target, bucket, key)
		}
		return h.putObject(w, r, state, target, bucket, key)
	case http.MethodPost:
		if _, ok := q["uploads"]; ok {
			return h.createMultipart(w, r, state, target, bucket, key)
		}
		if uploadID != "" {
			return h.completeMultipart(w, r, state, target, bucket, key, uploadID)
		}
		return contracts.NotImplemented("unsupported POST operation on an object")
	case http.MethodDelete:
		if uploadID != "" {
			return h.abortMultipart(w, r, state, target, bucket, key, uploadID)
		}
		return h.deleteObject(w, r, state, target, bucket, key)
	default:
		return contracts.NotImplemented("method is not supported on an object")
	}
}

// objectSubresources lists, per method, the query keys that ask for an object
// feature luxi does not implement. Rejecting them explicitly keeps a request
// such as DELETE /bucket/key?tagging from silently deleting the object.
var objectSubresources = map[string][]string{
	http.MethodGet:    {"acl", "tagging", "retention", "legal-hold", "torrent", "attributes", "select", "partNumber"},
	http.MethodHead:   {"partNumber"},
	http.MethodPut:    {"acl", "tagging", "retention", "legal-hold"},
	http.MethodPost:   {"restore", "select"},
	http.MethodDelete: {"tagging"},
}

func rejectUnsupportedObjectSubresource(method string, q url.Values) *contracts.S3Error {
	if q.Has("versionId") {
		return contracts.NotImplemented("object versioning is not supported by luxi")
	}
	for _, name := range objectSubresources[method] {
		if q.Has(name) {
			return contracts.NotImplemented("the object subresource " + name + " is not supported by luxi")
		}
	}
	return nil
}

func (h *Handler) getObject(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key string) *contracts.S3Error {
	cap := target.Backend.Capability()
	req := contracts.GetObjectRequest{}
	conds, serr := parseConditions(r)
	if serr != nil {
		return serr
	}
	if (conds.ifMatch != "" || conds.ifNoneMatch != "" || conds.ifModifiedSince != nil || conds.ifUnmodifiedSince != nil) && !cap.Conditional {
		return contracts.NotImplemented("conditional requests are not supported by this backend")
	}
	req.IfMatch, req.IfNoneMatch = conds.ifMatch, conds.ifNoneMatch
	req.IfModifiedSince, req.IfUnmodifiedSince = conds.ifModifiedSince, conds.ifUnmodifiedSince
	if raw := r.Header.Get("Range"); raw != "" {
		if !cap.Range {
			return contracts.NotImplemented("range requests are not supported by this backend")
		}
		spec, serr := parseRangeHeader(raw)
		if serr != nil {
			return serr
		}
		req.Range = spec
	}
	ssec, serr := parseSSECKey(r.Header, "")
	if serr != nil {
		return serr
	}
	result, err := target.Backend.GetObject(r.Context(), bucket, key, req)
	if err != nil {
		return contracts.MapError(err)
	}
	defer result.Body.Close()
	// The response carries the object metadata, so encryption is detected
	// without a second backend round-trip.
	ssecIV, ssecBlock, serr := requireSSEC(result.Info, ssec)
	if serr != nil {
		return serr
	}
	if ssecBlock != nil {
		offset := rangeStart(result.ContentRange)
		result.Body = decryptBody(result.Body, ssecBlock, ssecIV, offset)
		result.Info.UserMeta = stripInternalMeta(result.Info.UserMeta)
		setSSECResponseHeaders(w, ssec)
	}

	status := http.StatusOK
	length := result.Info.Size
	if result.ContentRange != "" {
		status = http.StatusPartialContent
		length = rangeLength(result.ContentRange)
	}
	writeObjectHeaders(w, result.Info, status, length)
	if result.ContentRange != "" {
		w.Header().Set("Content-Range", result.ContentRange)
	}
	w.WriteHeader(status)
	// Headers are already on the wire at this point, so a client disconnect is
	// not turned into an XML error response.
	_, _ = io.Copy(w, result.Body)
	state.key = key
	return nil
}

func (h *Handler) headObject(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key string) *contracts.S3Error {
	ssec, serr := parseSSECKey(r.Header, "")
	if serr != nil {
		return serr
	}
	info, err := target.Backend.HeadObject(r.Context(), bucket, key)
	if err != nil {
		return contracts.MapError(err)
	}
	if _, _, serr := requireSSEC(info, ssec); serr != nil {
		return serr
	}
	info.UserMeta = stripInternalMeta(info.UserMeta)
	if ssec != nil {
		setSSECResponseHeaders(w, ssec)
	}
	conds, serr := parseConditions(r)
	if serr != nil {
		return serr
	}
	if serr := applyConditions(info, conds, target.Backend.Capability()); serr != nil {
		return serr
	}
	writeObjectHeaders(w, info, http.StatusOK, info.Size)
	w.WriteHeader(http.StatusOK)
	state.key = key
	return nil
}

func (h *Handler) putObject(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key string) *contracts.S3Error {
	opts := putOptionsFromHeaders(r.Header)
	opts.ContentLength = requestContentLength(r)
	opts.IfMatch = r.Header.Get("If-Match")
	opts.IfNoneMatch = r.Header.Get("If-None-Match")
	if (opts.IfMatch != "" || opts.IfNoneMatch != "") && !target.Backend.Capability().ConditionalWrite {
		return contracts.NotImplemented("conditional writes are not supported by this backend")
	}
	if opts.IfNoneMatch != "" && opts.IfNoneMatch != "*" {
		return contracts.InvalidArgument("If-None-Match on PutObject only accepts *")
	}
	if r.Header.Get("x-amz-server-side-encryption") != "" {
		return contracts.NotImplemented("SSE-S3 and SSE-KMS are not supported; use SSE-C")
	}
	ssec, serr := parseSSECKey(r.Header, "")
	if serr != nil {
		return serr
	}
	opts.UserMeta = stripInternalMeta(opts.UserMeta)
	body := limitBody(r.Body, h.current().Config.Server.MaxBodySize, opts.ContentLength)
	body, serr = validatedBody(r.Header, body)
	if serr != nil {
		return serr
	}
	if ssec != nil {
		block, serr := sseBlock(ssec.key)
		if serr != nil {
			return serr
		}
		iv, serr := randomIV()
		if serr != nil {
			return serr
		}
		opts.UserMeta[sseMetaAlgorithm] = sseAlgorithmAES256
		opts.UserMeta[sseMetaIV] = base64.StdEncoding.EncodeToString(iv)
		opts.UserMeta[sseMetaKeyMD5] = ssec.keyMD5
		body = io.NopCloser(&encryptReader{inner: body, s: cipher.NewCTR(block, iv)})
		setSSECResponseHeaders(w, ssec)
	}
	info, err := target.Backend.PutObject(r.Context(), bucket, key, body, opts)
	if err != nil {
		return contracts.MapError(err)
	}
	w.Header().Set("ETag", info.ETag)
	state.key = key
	w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) copyObject(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key string) *contracts.S3Error {
	if r.Header.Get("x-amz-server-side-encryption-customer-algorithm") != "" ||
		r.Header.Get("x-amz-copy-source-server-side-encryption-customer-algorithm") != "" {
		return contracts.NotImplemented("CopyObject for SSE-C objects is not supported")
	}
	if !target.Backend.Capability().Copy {
		return contracts.NotImplemented("CopyObject is not supported by this backend")
	}
	srcBucket, srcKey, serr := parseCopySource(r.Header.Get("x-amz-copy-source"))
	if serr != nil {
		return serr
	}
	if serr := checkBucketAccess(srcBucket, state); serr != nil {
		return serr
	}
	opts := contracts.CopyObjectOptions{PutObjectOptions: putOptionsFromHeaders(r.Header)}
	switch directive := r.Header.Get("x-amz-metadata-directive"); {
	case directive == "", strings.EqualFold(directive, "COPY"):
	case strings.EqualFold(directive, "REPLACE"):
		opts.ReplaceMetadata = true
	default:
		return contracts.InvalidArgument("x-amz-metadata-directive must be COPY or REPLACE")
	}
	conds, serr := parseCopySourceConditions(r.Header)
	if serr != nil {
		return serr
	}
	opts.IfMatch, opts.IfNoneMatch = conds.ifMatch, conds.ifNoneMatch
	opts.IfModifiedSince, opts.IfUnmodifiedSince = conds.ifModifiedSince, conds.ifUnmodifiedSince
	info, err := target.Backend.CopyObject(r.Context(), srcBucket, srcKey, bucket, key, opts)
	if err != nil {
		return contracts.MapError(err)
	}
	state.key = key
	w.Header().Set("ETag", info.ETag)
	writeXML(w, http.StatusOK, copyObjectResultXML{ETag: info.ETag, LastModified: s3Time(info.ModTime)})
	return nil
}

func parseCopySource(raw string) (string, string, *contracts.S3Error) {
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", "", contracts.InvalidArgument("x-amz-copy-source is not URL-encoded correctly")
	}
	// AWS SDKs differ: boto3 sends "bucket/key", others send "/bucket/key".
	parts := strings.SplitN(strings.TrimPrefix(decoded, "/"), "/", 2)
	if len(parts) != 2 || parts[1] == "" {
		return "", "", contracts.InvalidArgument("x-amz-copy-source must include a bucket and key")
	}
	if err := contracts.ValidateBucketName(parts[0]); err != nil {
		return "", "", contracts.InvalidBucketName(parts[0])
	}
	key, err := contracts.ParseKey(parts[1])
	if err != nil {
		return "", "", contracts.MapError(err)
	}
	return parts[0], key, nil
}

func (h *Handler) deleteObject(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key string) *contracts.S3Error {
	if err := target.Backend.DeleteObject(r.Context(), bucket, key); err != nil {
		return contracts.MapError(err)
	}
	state.key = key
	w.WriteHeader(http.StatusNoContent)
	return nil
}
