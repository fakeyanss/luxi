package api

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/domain"
	"github.com/fakeyanss/luxi/internal/namespace"
)

func (h *Handler) listBuckets(w http.ResponseWriter, r *http.Request, state *requestState) *domain.S3Error {
	names, err := h.current().Resolver.BucketNames(r.Context())
	if err != nil {
		return domain.MapError(err)
	}
	state.backend = "namespace"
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

func (h *Handler) handleBucket(w http.ResponseWriter, r *http.Request, state *requestState, escapedBucket string) *domain.S3Error {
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

	switch r.Method {
	case http.MethodGet:
		return h.listObjects(w, r, state, bucket)
	case http.MethodHead:
		target, serr := h.resolve(bucket, state, false)
		if serr != nil {
			return serr
		}
		if err := target.Backend.HeadBucket(r.Context(), bucket); err != nil {
			return domain.MapError(err)
		}
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodPut:
		target, serr := h.resolveForBucketOp(bucket, state, true)
		if serr != nil {
			return serr
		}
		if !target.Backend.Capability().CreateBucket {
			return domain.NotImplemented("CreateBucket is not supported by this backend")
		}
		if err := target.Backend.CreateBucket(r.Context(), bucket); err != nil {
			return domain.MapError(err)
		}
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodDelete:
		target, serr := h.resolveForBucketOp(bucket, state, false)
		if serr != nil {
			return serr
		}
		if !target.Backend.Capability().DeleteBucket {
			return domain.NotImplemented("DeleteBucket is not supported by this backend")
		}
		if err := target.Backend.DeleteBucket(r.Context(), bucket); err != nil {
			return domain.MapError(err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	default:
		return domain.NotImplemented("method is not supported on a bucket")
	}
}

func usesListObjectsV2(q url.Values) bool {
	return q.Get("list-type") == "2" || q.Has("continuation-token") || q.Has("start-after")
}

func (h *Handler) listObjects(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *domain.S3Error {
	if !usesListObjectsV2(r.URL.Query()) {
		return h.listObjectsV1(w, r, state, bucket)
	}
	req, result, maxKeys, serr := h.collectListObjects(r, state, bucket, r.URL.Query())
	if serr != nil {
		return serr
	}
	contents, prefixes := listXMLEntries(result)
	writeXML(w, http.StatusOK, listObjectsXML{
		Xmlns:                 s3Namespace,
		Name:                  bucket,
		Prefix:                req.Prefix,
		Delimiter:             req.Delimiter,
		ContinuationToken:     req.ContinuationToken,
		NextContinuationToken: result.NextContinuationToken,
		StartAfter:            req.StartAfter,
		KeyCount:              len(contents) + len(prefixes),
		MaxKeys:               maxKeys,
		IsTruncated:           result.IsTruncated,
		EncodingType:          req.EncodingType,
		Contents:              contents,
		CommonPrefixes:        prefixes,
	})
	return nil
}

func (h *Handler) listObjectsV1(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *domain.S3Error {
	q := r.URL.Query()
	req, result, maxKeys, serr := h.collectListObjects(r, state, bucket, q)
	if serr != nil {
		return serr
	}
	contents, prefixes := listXMLEntries(result)
	nextMarker := ""
	if result.IsTruncated {
		nextMarker = lastListEntry(result)
	}
	writeXML(w, http.StatusOK, listObjectsV1XML{
		Xmlns:          s3Namespace,
		Name:           bucket,
		Prefix:         req.Prefix,
		Marker:         q.Get("marker"),
		NextMarker:     nextMarker,
		Delimiter:      req.Delimiter,
		MaxKeys:        maxKeys,
		IsTruncated:    result.IsTruncated,
		EncodingType:   req.EncodingType,
		Contents:       contents,
		CommonPrefixes: prefixes,
	})
	return nil
}

func (h *Handler) collectListObjects(r *http.Request, state *requestState, bucket string, q url.Values) (contracts.ListObjectsRequest, contracts.ListObjectsResult, int, *domain.S3Error) {
	target, serr := h.resolve(bucket, state, false)
	if serr != nil {
		return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, serr
	}
	delimiter := q.Get("delimiter")
	if delimiter != "" && !target.Backend.Capability().ListDelimiter {
		return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, domain.NotImplemented("delimiter listing is not supported by this backend")
	}
	maxKeys := 1000
	if raw := q.Get("max-keys"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return contracts.ListObjectsRequest{}, contracts.ListObjectsResult{}, 0, domain.InvalidArgument("max-keys must be a non-negative integer")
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
		EncodingType:      q.Get("encoding-type"),
	}
	if !usesListObjectsV2(q) {
		req.ContinuationToken = ""
		req.StartAfter = q.Get("marker")
	}
	result, err := target.Backend.ListObjects(r.Context(), req)
	if err != nil {
		return req, contracts.ListObjectsResult{}, maxKeys, domain.MapError(err)
	}
	return req, result, maxKeys, nil
}

func listXMLEntries(result contracts.ListObjectsResult) ([]objectXML, []prefixXML) {
	contents := make([]objectXML, 0, len(result.Objects))
	for _, obj := range result.Objects {
		contents = append(contents, objectXML{
			Key:          obj.Key,
			LastModified: s3Time(obj.LastModified),
			ETag:         obj.ETag,
			Size:         obj.Size,
			StorageClass: obj.StorageClass,
			Owner:        ownerXML{ID: "luxi", DisplayName: "luxi"},
		})
	}
	prefixes := make([]prefixXML, 0, len(result.CommonPrefixes))
	for _, p := range result.CommonPrefixes {
		prefixes = append(prefixes, prefixXML{Prefix: p})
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

func (h *Handler) handleObject(w http.ResponseWriter, r *http.Request, state *requestState, escapedBucket, escapedKey string) *domain.S3Error {
	bucket, serr := decodeBucket(escapedBucket)
	if serr != nil {
		return serr
	}
	key, err := domain.ParseKey(escapedKey)
	if err != nil {
		return domain.MapError(err)
	}
	if serr := checkBucketAccess(bucket, state); serr != nil {
		return serr
	}
	write := r.Method == http.MethodPut || r.Method == http.MethodDelete || r.Method == http.MethodPost
	target, serr := h.resolve(bucket, state, write)
	if serr != nil {
		return serr
	}
	q := r.URL.Query()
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
		return domain.NotImplemented("unsupported POST operation on an object")
	case http.MethodDelete:
		if uploadID != "" {
			return h.abortMultipart(w, r, state, target, bucket, key, uploadID)
		}
		return h.deleteObject(w, r, state, target, bucket, key)
	default:
		return domain.NotImplemented("method is not supported on an object")
	}
}

func (h *Handler) getObject(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key string) *domain.S3Error {
	cap := target.Backend.Capability()
	req := contracts.GetObjectRequest{}
	conds, serr := parseConditions(r)
	if serr != nil {
		return serr
	}
	if (conds.ifMatch != "" || conds.ifNoneMatch != "" || conds.ifModifiedSince != nil || conds.ifUnmodifiedSince != nil) && !cap.Conditional {
		return domain.NotImplemented("conditional requests are not supported by this backend")
	}
	req.IfMatch, req.IfNoneMatch = conds.ifMatch, conds.ifNoneMatch
	req.IfModifiedSince, req.IfUnmodifiedSince = conds.ifModifiedSince, conds.ifUnmodifiedSince
	if raw := r.Header.Get("Range"); raw != "" {
		if !cap.Range {
			return domain.NotImplemented("range requests are not supported by this backend")
		}
		spec, serr := parseRangeHeader(raw)
		if serr != nil {
			return serr
		}
		req.Range = spec
	}
	result, err := target.Backend.GetObject(r.Context(), bucket, key, req)
	if err != nil {
		return domain.MapError(err)
	}
	defer result.Body.Close()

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

func (h *Handler) headObject(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key string) *domain.S3Error {
	info, err := target.Backend.HeadObject(r.Context(), bucket, key)
	if err != nil {
		return domain.MapError(err)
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

func (h *Handler) putObject(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key string) *domain.S3Error {
	opts := putOptionsFromHeaders(r.Header)
	opts.ContentLength = requestContentLength(r)
	body := limitBody(r.Body, h.current().Config.Server.MaxBodySize, opts.ContentLength)
	info, err := target.Backend.PutObject(r.Context(), bucket, key, body, opts)
	if err != nil {
		return domain.MapError(err)
	}
	w.Header().Set("ETag", info.ETag)
	state.key = key
	w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) copyObject(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key string) *domain.S3Error {
	if !target.Backend.Capability().Copy {
		return domain.NotImplemented("CopyObject is not supported by this backend")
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
		return domain.InvalidArgument("x-amz-metadata-directive must be COPY or REPLACE")
	}
	opts.IfMatch = r.Header.Get("x-amz-copy-source-if-match")
	opts.IfNoneMatch = r.Header.Get("x-amz-copy-source-if-none-match")
	for _, item := range []struct {
		name string
		dst  **time.Time
	}{
		{"x-amz-copy-source-if-modified-since", &opts.IfModifiedSince},
		{"x-amz-copy-source-if-unmodified-since", &opts.IfUnmodifiedSince},
	} {
		raw := r.Header.Get(item.name)
		if raw == "" {
			continue
		}
		t, err := http.ParseTime(raw)
		if err != nil {
			return domain.InvalidArgument(item.name + " is not a valid HTTP date")
		}
		*item.dst = &t
	}
	info, err := target.Backend.CopyObject(r.Context(), srcBucket, srcKey, bucket, key, opts)
	if err != nil {
		return domain.MapError(err)
	}
	state.key = key
	w.Header().Set("ETag", info.ETag)
	writeXML(w, http.StatusOK, copyObjectResultXML{ETag: info.ETag, LastModified: s3Time(info.ModTime)})
	return nil
}

func parseCopySource(raw string) (string, string, *domain.S3Error) {
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", "", domain.InvalidArgument("x-amz-copy-source is not URL-encoded correctly")
	}
	// AWS SDKs differ: boto3 sends "bucket/key", others send "/bucket/key".
	parts := strings.SplitN(strings.TrimPrefix(decoded, "/"), "/", 2)
	if len(parts) != 2 || parts[1] == "" {
		return "", "", domain.InvalidArgument("x-amz-copy-source must include a bucket and key")
	}
	if err := domain.ValidateBucketName(parts[0]); err != nil {
		return "", "", domain.InvalidBucketName(parts[0])
	}
	key, err := domain.ParseKey(parts[1])
	if err != nil {
		return "", "", domain.MapError(err)
	}
	return parts[0], key, nil
}

func (h *Handler) deleteObject(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key string) *domain.S3Error {
	if err := target.Backend.DeleteObject(r.Context(), bucket, key); err != nil {
		return domain.MapError(err)
	}
	state.key = key
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) createMultipart(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key string) *domain.S3Error {
	if !target.Backend.Capability().Multipart {
		return domain.NotImplemented("multipart uploads are not supported by this backend")
	}
	upload, err := target.Backend.CreateMultipartUpload(r.Context(), bucket, key, putOptionsFromHeaders(r.Header))
	if err != nil {
		return domain.MapError(err)
	}
	state.key = key
	writeXML(w, http.StatusOK, initiateMultipartXML{Xmlns: s3Namespace, Bucket: bucket, Key: key, UploadID: upload.UploadID})
	return nil
}

func (h *Handler) uploadPart(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key, uploadID string, q url.Values) *domain.S3Error {
	if !target.Backend.Capability().Multipart {
		return domain.NotImplemented("multipart uploads are not supported by this backend")
	}
	n, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil || n < 1 || n > 10000 {
		return domain.InvalidArgument("partNumber must be an integer between 1 and 10000")
	}
	body := limitBody(r.Body, h.current().Config.Server.MaxBodySize, requestContentLength(r))
	part, err := target.Backend.UploadPart(r.Context(), bucket, key, uploadID, n, body)
	if err != nil {
		return domain.MapError(err)
	}
	w.Header().Set("ETag", part.ETag)
	state.key = key
	w.WriteHeader(http.StatusOK)
	return nil
}

func (h *Handler) completeMultipart(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key, uploadID string) *domain.S3Error {
	if !target.Backend.Capability().Multipart {
		return domain.NotImplemented("multipart uploads are not supported by this backend")
	}
	var req completeMultipartRequestXML
	if err := decodeXML(limitBody(r.Body, h.current().Config.Server.MaxBodySize), &req); err != nil {
		return domain.InvalidArgument("malformed CompleteMultipartUpload body")
	}
	parts := make([]contracts.CompletePart, 0, len(req.Parts))
	for _, p := range req.Parts {
		parts = append(parts, contracts.CompletePart{PartNumber: p.PartNumber, ETag: p.ETag})
	}
	info, err := target.Backend.CompleteMultipartUpload(r.Context(), bucket, key, uploadID, parts)
	if err != nil {
		return domain.MapError(err)
	}
	state.key = key
	writeXML(w, http.StatusOK, completeMultipartXML{
		Xmlns:  s3Namespace,
		Bucket: bucket,
		Key:    key,
		ETag:   info.ETag,
	})
	return nil
}

func (h *Handler) abortMultipart(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key, uploadID string) *domain.S3Error {
	if !target.Backend.Capability().Multipart {
		return domain.NotImplemented("multipart uploads are not supported by this backend")
	}
	if err := target.Backend.AbortMultipartUpload(r.Context(), bucket, key, uploadID); err != nil {
		return domain.MapError(err)
	}
	state.key = key
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *Handler) listParts(w http.ResponseWriter, r *http.Request, state *requestState, target namespace.Target, bucket, key, uploadID string) *domain.S3Error {
	if !target.Backend.Capability().Multipart {
		return domain.NotImplemented("multipart uploads are not supported by this backend")
	}
	result, err := target.Backend.ListParts(r.Context(), bucket, key, uploadID)
	if err != nil {
		return domain.MapError(err)
	}
	parts := make([]partXML, 0, len(result.Parts))
	for _, p := range result.Parts {
		parts = append(parts, partXML{PartNumber: p.PartNumber, ETag: p.ETag, Size: p.Size, LastModified: s3Time(p.LastModified)})
	}
	state.key = key
	writeXML(w, http.StatusOK, listPartsXML{Xmlns: s3Namespace, Bucket: bucket, Key: key, UploadID: uploadID, Parts: parts})
	return nil
}

func (h *Handler) listMultipartUploads(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *domain.S3Error {
	target, serr := h.resolve(bucket, state, false)
	if serr != nil {
		return serr
	}
	if !target.Backend.Capability().Multipart {
		return domain.NotImplemented("multipart uploads are not supported by this backend")
	}
	uploads, err := target.Backend.ListMultipartUploads(r.Context(), bucket)
	if err != nil {
		return domain.MapError(err)
	}
	out := make([]uploadXML, 0, len(uploads))
	for _, u := range uploads {
		out = append(out, uploadXML{
			Key: u.Key, UploadID: u.UploadID, Initiated: s3Time(u.Initiated),
			Initiator: ownerXML{ID: "luxi", DisplayName: "luxi"},
			Owner:     ownerXML{ID: "luxi", DisplayName: "luxi"},
		})
	}
	writeXML(w, http.StatusOK, listUploadsXML{Xmlns: s3Namespace, Bucket: bucket, Uploads: out})
	return nil
}

func (h *Handler) deleteObjects(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *domain.S3Error {
	target, serr := h.resolve(bucket, state, true)
	if serr != nil {
		return serr
	}
	if !target.Backend.Capability().DeleteMulti {
		return domain.NotImplemented("DeleteObjects is not supported by this backend")
	}
	var req deleteObjectsXML
	if err := decodeXML(limitBody(r.Body, h.current().Config.Server.MaxBodySize), &req); err != nil {
		return domain.InvalidArgument("malformed DeleteObjects body")
	}
	result := deleteResultXML{Xmlns: s3Namespace}
	for _, obj := range req.Objects {
		key, err := domain.ParseKey(obj.Key)
		if err != nil {
			result.Errors = append(result.Errors, struct {
				Key     string `xml:"Key"`
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			}{Key: obj.Key, Code: "InvalidArgument", Message: "invalid object key"})
			continue
		}
		if err := target.Backend.DeleteObject(r.Context(), bucket, key); err != nil {
			serr := domain.MapError(err)
			result.Errors = append(result.Errors, struct {
				Key     string `xml:"Key"`
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			}{Key: obj.Key, Code: serr.Code, Message: serr.Message})
			continue
		}
		result.Deleted = append(result.Deleted, struct {
			Key string `xml:"Key"`
		}{Key: obj.Key})
	}
	writeXML(w, http.StatusOK, result)
	return nil
}

func (h *Handler) resolveForBucketOp(bucket string, state *requestState, creating bool) (namespace.Target, *domain.S3Error) {
	target, serr := h.current().Resolver.ResolveForBucketOperation(bucket, creating)
	if serr != nil {
		return target, serr
	}
	state.bucket = bucket
	state.backend = target.BackendName
	return target, nil
}

func decodeBucket(escaped string) (string, *domain.S3Error) {
	name, err := url.PathUnescape(escaped)
	if err != nil || domain.ValidateBucketName(name) != nil {
		return "", domain.InvalidBucketName(escaped)
	}
	return name, nil
}

func checkBucketAccess(bucket string, state *requestState) *domain.S3Error {
	if !state.principal.CanAccessBucket(bucket) {
		return domain.AccessDenied("access to the requested bucket is denied")
	}
	return nil
}

type conditions struct {
	ifMatch           string
	ifNoneMatch       string
	ifModifiedSince   *time.Time
	ifUnmodifiedSince *time.Time
}

func parseConditions(r *http.Request) (conditions, *domain.S3Error) {
	var c conditions
	c.ifMatch = r.Header.Get("If-Match")
	c.ifNoneMatch = r.Header.Get("If-None-Match")
	for _, item := range []struct {
		name string
		dst  **time.Time
	}{
		{"If-Modified-Since", &c.ifModifiedSince},
		{"If-Unmodified-Since", &c.ifUnmodifiedSince},
	} {
		raw := r.Header.Get(item.name)
		if raw == "" {
			continue
		}
		t, err := http.ParseTime(raw)
		if err != nil {
			return c, domain.InvalidArgument(item.name + " is not a valid HTTP date")
		}
		*item.dst = &t
	}
	return c, nil
}

func applyConditions(info contracts.ObjectInfo, c conditions, cap contracts.Capability) *domain.S3Error {
	matched := func(value string) bool {
		return value == "*" || strings.Trim(value, `"`) == strings.Trim(info.ETag, `"`)
	}
	if c.ifMatch != "" && !matched(c.ifMatch) {
		return domain.PreconditionFailed("If-Match condition failed")
	}
	if c.ifNoneMatch != "" && matched(c.ifNoneMatch) {
		return domain.NewS3Error("NotModified", "If-None-Match condition matched", http.StatusNotModified)
	}
	if c.ifModifiedSince != nil && !info.ModTime.Truncate(time.Second).After(c.ifModifiedSince.Truncate(time.Second)) {
		return domain.NewS3Error("NotModified", "resource has not been modified", http.StatusNotModified)
	}
	if c.ifUnmodifiedSince != nil && info.ModTime.Truncate(time.Second).After(c.ifUnmodifiedSince.Truncate(time.Second)) {
		return domain.PreconditionFailed("If-Unmodified-Since condition failed")
	}
	if (c.ifMatch != "" || c.ifNoneMatch != "" || c.ifModifiedSince != nil || c.ifUnmodifiedSince != nil) && !cap.Conditional {
		return domain.NotImplemented("conditional requests are not supported by this backend")
	}
	return nil
}

func parseRangeHeader(raw string) (*contracts.RangeSpec, *domain.S3Error) {
	if !strings.HasPrefix(raw, "bytes=") {
		return nil, domain.InvalidRange("range must use the bytes unit")
	}
	value := strings.TrimPrefix(raw, "bytes=")
	if strings.Contains(value, ",") {
		return nil, domain.InvalidArgument("multiple byte ranges are not supported")
	}
	if strings.HasPrefix(value, "-") {
		n, err := strconv.ParseInt(value[1:], 10, 64)
		if err != nil || n <= 0 {
			return nil, domain.InvalidRange("invalid suffix range")
		}
		return &contracts.RangeSpec{End: n, Suffix: true}, nil
	}
	parts := strings.SplitN(value, "-", 2)
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 {
		return nil, domain.InvalidRange("invalid range start")
	}
	end := int64(-1)
	if len(parts) == 2 && parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start {
			return nil, domain.InvalidRange("invalid range end")
		}
	}
	return &contracts.RangeSpec{Start: start, End: end}, nil
}

func writeObjectHeaders(w http.ResponseWriter, info contracts.ObjectInfo, status int, length int64) {
	if info.ETag != "" {
		w.Header().Set("ETag", info.ETag)
	}
	if info.ContentType != "" {
		w.Header().Set("Content-Type", info.ContentType)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if info.ContentMD5 != "" {
		w.Header().Set("Content-MD5", info.ContentMD5)
	}
	w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("x-amz-storage-class", info.StorageClass)
	for k, v := range info.UserMeta {
		w.Header().Set(http.CanonicalHeaderKey("x-amz-meta-"+k), v)
	}
	_ = status
}

func rangeLength(contentRange string) int64 {
	// Format: bytes start-end/total
	fields := strings.Fields(contentRange)
	if len(fields) < 2 {
		return 0
	}
	bounds := strings.SplitN(fields[1], "-", 2)
	if len(bounds) != 2 {
		return 0
	}
	end := strings.SplitN(bounds[1], "/", 2)[0]
	start, _ := strconv.ParseInt(bounds[0], 10, 64)
	last, _ := strconv.ParseInt(end, 10, 64)
	return last - start + 1
}

func decodeXML(body io.Reader, target any) error {
	dec := xml.NewDecoder(body)
	return dec.Decode(target)
}

// requestContentLength returns the decoded payload length. AWS SDK clients
// using aws-chunked set x-amz-decoded-content-length because the HTTP
// Content-Length describes the signed chunk envelope, not the object data.
func requestContentLength(r *http.Request) int64 {
	if strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "aws-chunked") {
		raw := r.Header.Get("X-Amz-Decoded-Content-Length")
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			return n
		}
		return -1
	}
	return r.ContentLength
}

func putOptionsFromHeaders(header http.Header) contracts.PutObjectOptions {
	meta := make(map[string]string)
	const prefix = "X-Amz-Meta-"
	for name := range header {
		if strings.HasPrefix(name, prefix) {
			key := strings.ToLower(strings.TrimPrefix(name, prefix))
			meta[key] = header.Get(name)
		}
	}
	return contracts.PutObjectOptions{
		ContentType:  header.Get("Content-Type"),
		ContentMD5:   header.Get("Content-MD5"),
		UserMeta:     meta,
		StorageClass: header.Get("x-amz-storage-class"),
	}
}
