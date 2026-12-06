package api

import (
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/routing"
)

func (h *Handler) listBuckets(w http.ResponseWriter, r *http.Request, state *requestState) *contracts.S3Error {
	names, err := h.current().Resolver.BucketNames(r.Context())
	if err != nil {
		return contracts.MapError(err)
	}
	state.backend = "routing"
	visible := make([]bucketXML, 0, len(names))
	for _, name := range names {
		if !state.principal.CanAccessBucket(name) {
			continue
		}
		visible = append(visible, bucketXML{Name: name, CreationDate: s3Time(time.Time{})})
	}
	writeXML(w, http.StatusOK, listBucketsXML{
		Xmlns:   s3Namespace,
		Owner:   ownerXML{ID: "luxi", DisplayName: "luxi"},
		Buckets: visible,
	})
	return nil
}

func (h *Handler) handleBucket(w http.ResponseWriter, r *http.Request, state *requestState, escapedBucket string) *contracts.S3Error {
	bucket, serr := decodeBucket(escapedBucket)
	if serr != nil {
		return serr
	}
	if serr := checkBucketAccess(bucket, state); serr != nil {
		return serr
	}
	q := r.URL.Query()
	if _, ok := q["uploads"]; ok && r.Method == http.MethodGet {
		return h.listMultipartUploads(w, r, state, bucket)
	}
	if _, ok := q["delete"]; ok && r.Method == http.MethodPost {
		return h.deleteObjects(w, r, state, bucket)
	}
	if r.Method == http.MethodGet && q.Has("location") {
		return h.getBucketLocation(w, state)
	}
	if handled, serr := h.bucketSubresource(w, r, state, bucket); handled {
		return serr
	}
	if serr := rejectUnsupportedBucketSubresource(r.Method, q); serr != nil {
		return serr
	}

	switch r.Method {
	case http.MethodGet:
		return h.listObjects(w, r, state, bucket)
	case http.MethodHead:
		target, serr := h.resolve(bucket, state, false)
		if serr != nil {
			return serr
		}
		if err := target.Backend.HeadBucket(r.Context(), bucket); err != nil {
			return contracts.MapError(err)
		}
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodPut:
		target, serr := h.resolveForBucketOp(bucket, state, true)
		if serr != nil {
			return serr
		}
		if !target.Backend.Capability().CreateBucket {
			return contracts.NotImplemented("CreateBucket is not supported by this backend")
		}
		if err := target.Backend.CreateBucket(r.Context(), bucket); err != nil {
			return contracts.MapError(err)
		}
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodDelete:
		target, serr := h.resolveForBucketOp(bucket, state, false)
		if serr != nil {
			return serr
		}
		if !target.Backend.Capability().DeleteBucket {
			return contracts.NotImplemented("DeleteBucket is not supported by this backend")
		}
		if err := target.Backend.DeleteBucket(r.Context(), bucket); err != nil {
			return contracts.MapError(err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	default:
		return contracts.NotImplemented("method is not supported on a bucket")
	}
}

// bucketSubresources lists the bucket query keys that select a bucket feature.
// Anything in this set that luxi does not implement must be rejected: without
// this guard, PUT /bucket?versioning would create the bucket and
// DELETE /bucket?tagging would delete it.
var bucketSubresources = map[string][]string{
	http.MethodGet: {
		"acl", "policy", "policyStatus", "cors", "website", "lifecycle", "logging",
		"notification", "encryption", "object-lock", "requestPayment", "replication",
		"accelerate", "versioning", "tagging", "ownershipControls",
		"publicAccessBlock", "intelligent-tiering", "analytics", "metrics",
		"inventory", "versions",
	},
	http.MethodPut: {
		"acl", "policy", "cors", "website", "lifecycle", "logging", "notification",
		"encryption", "object-lock", "requestPayment", "replication", "accelerate",
		"versioning", "tagging", "ownershipControls", "publicAccessBlock",
		"intelligent-tiering", "analytics", "metrics", "inventory",
	},
	http.MethodDelete: {
		"policy", "cors", "website", "lifecycle", "encryption", "replication",
		"tagging", "ownershipControls", "publicAccessBlock", "intelligent-tiering",
		"analytics", "metrics", "inventory",
	},
}

func rejectUnsupportedBucketSubresource(method string, q url.Values) *contracts.S3Error {
	for _, name := range bucketSubresources[method] {
		if q.Has(name) {
			return contracts.NotImplemented("the bucket subresource " + name + " is not supported by luxi")
		}
	}
	return nil
}

// getBucketLocation answers like a region whose location constraint is empty,
// which is how S3 represents us-east-1. luxi verifies SigV4 with us-east-1, so
// this is the truthful answer.
func (h *Handler) getBucketLocation(w http.ResponseWriter, state *requestState) *contracts.S3Error {
	state.backend = "routing"
	writeXML(w, http.StatusOK, locationConstraintXML{Xmlns: s3Namespace})
	return nil
}

func usesListObjectsV2(q url.Values) bool {
	return q.Get("list-type") == "2" || q.Has("continuation-token") || q.Has("start-after")
}

func (h *Handler) listObjects(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *contracts.S3Error {
	if !usesListObjectsV2(r.URL.Query()) {
		return h.listObjectsV1(w, r, state, bucket)
	}
	req, result, maxKeys, encoding, serr := h.collectListObjects(r, state, bucket, r.URL.Query())
	if serr != nil {
		return serr
	}
	encode := func(v string) string { return encodeListValue(v, encoding) }
	contents, prefixes := listXMLEntriesWith(result, encode)
	writeXML(w, http.StatusOK, listObjectsXML{
		Xmlns:                 s3Namespace,
		Name:                  bucket,
		Prefix:                encode(req.Prefix),
		Delimiter:             encode(req.Delimiter),
		ContinuationToken:     encode(req.ContinuationToken),
		NextContinuationToken: encode(result.NextContinuationToken),
		StartAfter:            encode(req.StartAfter),
		KeyCount:              len(contents) + len(prefixes),
		MaxKeys:               maxKeys,
		IsTruncated:           result.IsTruncated,
		EncodingType:          encoding,
		Contents:              contents,
		CommonPrefixes:        prefixes,
	})
	return nil
}

func (h *Handler) listObjectsV1(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *contracts.S3Error {
	q := r.URL.Query()
	req, result, maxKeys, encoding, serr := h.collectListObjects(r, state, bucket, q)
	if serr != nil {
		return serr
	}
	encode := func(v string) string { return encodeListValue(v, encoding) }
	contents, prefixes := listXMLEntriesWith(result, encode)
	nextMarker := ""
	if result.IsTruncated {
		nextMarker = encode(lastListEntry(result))
	}
	writeXML(w, http.StatusOK, listObjectsV1XML{
		Xmlns:          s3Namespace,
		Name:           bucket,
		Prefix:         encode(req.Prefix),
		Marker:         encode(q.Get("marker")),
		NextMarker:     nextMarker,
		Delimiter:      encode(req.Delimiter),
		MaxKeys:        maxKeys,
		IsTruncated:    result.IsTruncated,
		EncodingType:   encoding,
		Contents:       contents,
		CommonPrefixes: prefixes,
	})
	return nil
}

func (h *Handler) collectListObjects(r *http.Request, state *requestState, bucket string, q url.Values) (contracts.ListObjectsRequest, contracts.ListObjectsResult, int, string, *contracts.S3Error) {
	target, serr := h.resolve(bucket, state, false)
	if serr != nil {
		return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, "", serr
	}
	delimiter := q.Get("delimiter")
	if delimiter != "" {
		// S3 defines delimiter as a single character. Multi-character values
		// have no portable semantics across backends, so reject them here.
		if utf8.RuneCountInString(delimiter) != 1 {
			return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, "", contracts.InvalidArgument("delimiter must be a single character")
		}
		if !target.Backend.Capability().ListDelimiter {
			return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, "", contracts.NotImplemented("delimiter listing is not supported by this backend")
		}
	}
	encoding := q.Get("encoding-type")
	if encoding != "" && encoding != "url" {
		return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, "", contracts.InvalidArgument("encoding-type must be url")
	}
	maxKeys := 1000
	if raw := q.Get("max-keys"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, "", contracts.InvalidArgument("max-keys must be a non-negative integer")
		}
		maxKeys = n
	}
	req := contracts.ListObjectsRequest{
		Bucket:            bucket,
		Prefix:            q.Get("prefix"),
		Delimiter:         delimiter,
		ContinuationToken: q.Get("continuation-token"),
		StartAfter:        q.Get("start-after"),
		MaxKeys:           maxKeys,
	}
	if !usesListObjectsV2(q) {
		req.ContinuationToken = ""
		req.StartAfter = q.Get("marker")
	}
	result, err := target.Backend.ListObjects(r.Context(), req)
	if err != nil {
		return req, contracts.ListObjectsResult{}, maxKeys, encoding, contracts.MapError(err)
	}
	return req, result, maxKeys, encoding, nil
}

// encodeListValue applies the S3 encoding-type=url rule at the protocol edge.
// Backends always return raw keys, so encoding is never delegated upstream:
// SDK-backed providers may already encode their own responses.
func encodeListValue(value, encoding string) string {
	if encoding == "url" {
		return url.QueryEscape(value)
	}
	return value
}

func listXMLEntriesWith(result contracts.ListObjectsResult, encode func(string) string) ([]objectXML, []prefixXML) {
	contents := make([]objectXML, 0, len(result.Objects))
	for _, obj := range result.Objects {
		contents = append(contents, objectXML{
			Key:          encode(obj.Key),
			LastModified: s3Time(obj.LastModified),
			ETag:         obj.ETag,
			Size:         obj.Size,
			StorageClass: obj.StorageClass,
			Owner:        ownerXML{ID: "luxi", DisplayName: "luxi"},
		})
	}
	prefixes := make([]prefixXML, 0, len(result.CommonPrefixes))
	for _, p := range result.CommonPrefixes {
		prefixes = append(prefixes, prefixXML{Prefix: encode(p)})
	}
	return contents, prefixes
}

func lastListEntry(result contracts.ListObjectsResult) string {
	if len(result.Objects) > 0 {
		return result.Objects[len(result.Objects)-1].Key
	}
	if len(result.CommonPrefixes) > 0 {
		return result.CommonPrefixes[len(result.CommonPrefixes)-1]
	}
	return ""
}

func (h *Handler) deleteObjects(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *contracts.S3Error {
	target, serr := h.resolve(bucket, state, true)
	if serr != nil {
		return serr
	}
	if !target.Backend.Capability().DeleteMulti {
		return contracts.NotImplemented("DeleteObjects is not supported by this backend")
	}
	var req deleteObjectsXML
	if err := decodeXML(limitBody(r.Body, h.current().Config.Server.MaxBodySize), &req); err != nil {
		return contracts.InvalidArgument("malformed DeleteObjects body")
	}
	result := deleteResultXML{Xmlns: s3Namespace}
	for _, obj := range req.Objects {
		key, err := contracts.ParseKey(obj.Key)
		if err != nil {
			result.Errors = append(result.Errors, struct {
				Key     string `xml:"Key"`
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			}{Key: obj.Key, Code: "InvalidArgument", Message: "invalid object key"})
			continue
		}
		if err := target.Backend.DeleteObject(r.Context(), bucket, key); err != nil {
			serr := contracts.MapError(err)
			result.Errors = append(result.Errors, struct {
				Key     string `xml:"Key"`
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			}{Key: obj.Key, Code: serr.Code, Message: serr.Message})
			continue
		}
		if !req.Quiet {
			result.Deleted = append(result.Deleted, struct {
				Key string `xml:"Key"`
			}{Key: obj.Key})
		}
	}
	writeXML(w, http.StatusOK, result)
	return nil
}

func (h *Handler) resolveForBucketOp(bucket string, state *requestState, creating bool) (routing.Target, *contracts.S3Error) {
	target, serr := h.current().Resolver.ResolveForBucketOperation(bucket, creating)
	if serr != nil {
		return target, serr
	}
	state.bucket = bucket
	state.backend = target.BackendName
	return target, nil
}

func decodeBucket(escaped string) (string, *contracts.S3Error) {
	name, err := url.PathUnescape(escaped)
	if err != nil || contracts.ValidateBucketName(name) != nil {
		return "", contracts.InvalidBucketName(escaped)
	}
	return name, nil
}

func checkBucketAccess(bucket string, state *requestState) *contracts.S3Error {
	if !state.principal.CanAccessBucket(bucket) {
		return contracts.AccessDenied("access to the requested bucket is denied")
	}
	return nil
}

// bucketSubresource passes the lifecycle configuration through to backends that
// implement the optional interface. The payload is opaque: luxi neither parses
// nor rewrites it, so provider-specific dialects survive. ACL, bucket policy and
// tagging are deliberately left out; see the s3 backend for the reasoning.
func (h *Handler) bucketSubresource(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) (bool, *contracts.S3Error) {
	if !r.URL.Query().Has("lifecycle") {
		return false, nil
	}
	write := r.Method == http.MethodPut || r.Method == http.MethodDelete
	target, serr := h.resolve(bucket, state, write)
	if serr != nil {
		// A denied identity is reported as such; without this the request would
		// fall through to the 501 guard and hide the real cause.
		return true, serr
	}
	sub, ok := target.Backend.(contracts.BucketSubresourceBackend)
	if !ok || !sub.SupportsBucketSubresource("lifecycle") {
		// The backend cannot serve the subresource at all. Existence is still
		// probed first so a typo reads as 404 instead of 501.
		if err := target.Backend.HeadBucket(r.Context(), bucket); err != nil {
			return true, contracts.MapError(err)
		}
		return false, nil
	}
	name := "lifecycle"
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		result, err := sub.GetBucketSubresource(r.Context(), bucket, name)
		if err != nil {
			return true, contracts.MapError(err)
		}
		if result.ContentType != "" {
			w.Header().Set("Content-Type", result.ContentType)
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(result.Body)
		}
		return true, nil
	case http.MethodPut:
		body := limitBody(r.Body, h.current().Config.Server.MaxBodySize, requestContentLength(r))
		if err := sub.PutBucketSubresource(r.Context(), bucket, name, body, requestContentLength(r), r.Header.Get("Content-Type")); err != nil {
			return true, contracts.MapError(err)
		}
		w.WriteHeader(http.StatusOK)
		return true, nil
	case http.MethodDelete:
		if err := sub.DeleteBucketSubresource(r.Context(), bucket, name); err != nil {
			return true, contracts.MapError(err)
		}
		w.WriteHeader(http.StatusNoContent)
		return true, nil
	default:
		return true, contracts.NotImplemented("method is not supported on a bucket subresource")
	}
}

func (h *Handler) subresourceBackend(bucket string, state *requestState, method string) (contracts.BucketSubresourceBackend, bool, *contracts.S3Error) {
	write := method == http.MethodPut || method == http.MethodDelete
	target, serr := h.resolve(bucket, state, write)
	if serr != nil {
		return nil, false, serr
	}
	sub, ok := target.Backend.(contracts.BucketSubresourceBackend)
	return sub, ok, nil
}
