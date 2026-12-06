package api

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/routing"
)

func (h *Handler) createMultipart(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key string) *contracts.S3Error {
	if r.Header.Get("x-amz-server-side-encryption-customer-algorithm") != "" {
		return contracts.NotImplemented("multipart uploads with SSE-C are not supported")
	}
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	upload, err := target.Backend.CreateMultipartUpload(r.Context(), bucket, key, putOptionsFromHeaders(r.Header))
	if err != nil {
		return contracts.MapError(err)
	}
	state.key = key
	writeXML(w, http.StatusOK, initiateMultipartXML{Xmlns: s3Namespace, Bucket: bucket, Key: key, UploadID: upload.UploadID})
	return nil
}

func (h *Handler) uploadPart(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key, uploadID string, q url.Values) *contracts.S3Error {
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	n, serr := parsePartNumber(q.Get("partNumber"))
	if serr != nil {
		return serr
	}
	body := limitBody(r.Body, h.current().Config.Server.MaxBodySize, requestContentLength(r))
	body, serr = validatedBody(r.Header, body)
	if serr != nil {
		return serr
	}
	part, err := target.Backend.UploadPart(r.Context(), bucket, key, uploadID, n, body)
	if err != nil {
		return contracts.MapError(err)
	}
	w.Header().Set("ETag", part.ETag)
	state.key = key
	w.WriteHeader(http.StatusOK)
	return nil
}

// uploadPartCopy implements UploadPartCopy by reading the requested source
// range and streaming it into the destination part. It works across backends
// because it only needs GetObject and UploadPart.
func (h *Handler) uploadPartCopy(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key, uploadID string, q url.Values) *contracts.S3Error {
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	n, serr := parsePartNumber(q.Get("partNumber"))
	if serr != nil {
		return serr
	}
	srcBucket, srcKey, serr := parseCopySource(r.Header.Get("x-amz-copy-source"))
	if serr != nil {
		return serr
	}
	if serr := checkBucketAccess(srcBucket, state); serr != nil {
		return serr
	}
	conds, serr := parseCopySourceConditions(r.Header)
	if serr != nil {
		return serr
	}
	req := contracts.GetObjectRequest{}
	if raw := r.Header.Get("x-amz-copy-source-range"); raw != "" {
		spec, serr := parseRangeHeader(raw)
		if serr != nil {
			return serr
		}
		// S3 requires an explicit first-last range for a copied part.
		if spec.Suffix || spec.End < 0 {
			return contracts.InvalidArgument("x-amz-copy-source-range must be of the form bytes=first-last")
		}
		req.Range = spec
	}

	// The source may live on another backend, so resolve it separately and
	// restore the destination route for access logging.
	dstBucket, dstBackend, dstKey := state.bucket, state.backend, state.key
	srcTarget, serr := h.resolve(srcBucket, state, false)
	if serr != nil {
		return serr
	}
	src, err := srcTarget.Backend.GetObject(r.Context(), srcBucket, srcKey, req)
	if err != nil {
		return contracts.MapError(err)
	}
	defer src.Body.Close()
	if serr := applyCopyConditions(src.Info, conds); serr != nil {
		return serr
	}
	state.bucket, state.backend, state.key = dstBucket, dstBackend, dstKey

	part, err := target.Backend.UploadPart(r.Context(), bucket, key, uploadID, n, src.Body)
	if err != nil {
		return contracts.MapError(err)
	}
	state.key = key
	writeXML(w, http.StatusOK, copyPartResultXML{
		ETag:         part.ETag,
		LastModified: s3Time(part.LastModified),
	})
	return nil
}

func parsePartNumber(raw string) (int, *contracts.S3Error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 10000 {
		return 0, contracts.InvalidArgument("partNumber must be an integer between 1 and 10000")
	}
	return n, nil
}

func (h *Handler) completeMultipart(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key, uploadID string) *contracts.S3Error {
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	var req completeMultipartRequestXML
	if err := decodeXML(limitBody(r.Body, h.current().Config.Server.MaxBodySize), &req); err != nil {
		return contracts.InvalidArgument("malformed CompleteMultipartUpload body")
	}
	parts := make([]contracts.CompletePart, 0, len(req.Parts))
	for _, p := range req.Parts {
		parts = append(parts, contracts.CompletePart{PartNumber: p.PartNumber, ETag: p.ETag})
	}
	info, err := target.Backend.CompleteMultipartUpload(r.Context(), bucket, key, uploadID, parts)
	if err != nil {
		return contracts.MapError(err)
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

func (h *Handler) abortMultipart(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key, uploadID string) *contracts.S3Error {
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	if err := target.Backend.AbortMultipartUpload(r.Context(), bucket, key, uploadID); err != nil {
		return contracts.MapError(err)
	}
	state.key = key
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// listParts honours part-number-marker and max-parts. Pagination happens here
// so every backend keeps returning its full part list.
func (h *Handler) listParts(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key, uploadID string) *contracts.S3Error {
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	q := r.URL.Query()
	marker, serr := nonNegativeInt(q.Get("part-number-marker"), 0, "part-number-marker")
	if serr != nil {
		return serr
	}
	maxParts, serr := positiveInt(q.Get("max-parts"), 1000, 1000, "max-parts")
	if serr != nil {
		return serr
	}
	result, err := target.Backend.ListParts(r.Context(), bucket, key, uploadID)
	if err != nil {
		return contracts.MapError(err)
	}
	parts := make([]contracts.Part, 0, len(result.Parts))
	for _, p := range result.Parts {
		if p.PartNumber <= marker {
			continue
		}
		parts = append(parts, p)
	}
	truncated := false
	if len(parts) > maxParts {
		parts = parts[:maxParts]
		truncated = true
	}
	out := make([]partXML, 0, len(parts))
	for _, p := range parts {
		out = append(out, partXML{PartNumber: p.PartNumber, ETag: p.ETag, Size: p.Size, LastModified: s3Time(p.LastModified)})
	}
	next := 0
	if truncated && len(parts) > 0 {
		next = parts[len(parts)-1].PartNumber
	}
	state.key = key
	writeXML(w, http.StatusOK, listPartsXML{
		Xmlns:                s3Namespace,
		Bucket:               bucket,
		Key:                  key,
		UploadID:             uploadID,
		PartNumberMarker:     marker,
		NextPartNumberMarker: next,
		MaxParts:             maxParts,
		IsTruncated:          truncated,
		Parts:                out,
	})
	return nil
}

// listMultipartUploads applies prefix, delimiter, key-marker, upload-id-marker
// and max-uploads in the protocol layer, and sorts by key then upload ID as S3
// specifies.
func (h *Handler) listMultipartUploads(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *contracts.S3Error {
	target, serr := h.resolve(bucket, state, false)
	if serr != nil {
		return serr
	}
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	q := r.URL.Query()
	prefix := q.Get("prefix")
	delimiter := q.Get("delimiter")
	keyMarker := q.Get("key-marker")
	uploadIDMarker := q.Get("upload-id-marker")
	if delimiter != "" && !target.Backend.Capability().ListDelimiter {
		return contracts.NotImplemented("delimiter listing is not supported by this backend")
	}
	maxUploads, serr := positiveInt(q.Get("max-uploads"), 1000, 1000, "max-uploads")
	if serr != nil {
		return serr
	}
	encoding := q.Get("encoding-type")
	if encoding != "" && encoding != "url" {
		return contracts.InvalidArgument("encoding-type must be url")
	}
	encode := func(v string) string { return encodeListValue(v, encoding) }

	uploads, err := target.Backend.ListMultipartUploads(r.Context(), bucket)
	if err != nil {
		return contracts.MapError(err)
	}
	sort.Slice(uploads, func(i, j int) bool {
		if uploads[i].Key != uploads[j].Key {
			return uploads[i].Key < uploads[j].Key
		}
		return uploads[i].UploadID < uploads[j].UploadID
	})

	// Walk the sorted uploads and fold keys below the delimiter into common
	// prefixes. Both uploads and prefixes count toward max-uploads, as in S3.
	type item struct {
		key, uploadID string
		initiated     string
		prefix        bool
	}
	items := make([]item, 0, len(uploads))
	seenPrefix := make(map[string]struct{})
	for _, u := range uploads {
		if prefix != "" && !strings.HasPrefix(u.Key, prefix) {
			continue
		}
		if beforeMultipartMarker(u.Key, u.UploadID, keyMarker, uploadIDMarker) {
			continue
		}
		if delimiter != "" {
			rest := u.Key[len(prefix):]
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				common := prefix + rest[:idx+len(delimiter)]
				if _, ok := seenPrefix[common]; ok {
					continue
				}
				seenPrefix[common] = struct{}{}
				items = append(items, item{key: common, prefix: true})
				continue
			}
		}
		items = append(items, item{key: u.Key, uploadID: u.UploadID, initiated: s3Time(u.Initiated)})
	}

	truncated := false
	if len(items) > maxUploads {
		items = items[:maxUploads]
		truncated = true
	}
	out := make([]uploadXML, 0, len(items))
	prefixes := make([]prefixXML, 0)
	for _, e := range items {
		if e.prefix {
			prefixes = append(prefixes, prefixXML{Prefix: encode(e.key)})
			continue
		}
		out = append(out, uploadXML{
			Key: encode(e.key), UploadID: e.uploadID, Initiated: e.initiated,
			Initiator: ownerXML{ID: "luxi", DisplayName: "luxi"},
			Owner:     ownerXML{ID: "luxi", DisplayName: "luxi"},
		})
	}
	nextKey, nextUploadID := "", ""
	if truncated && len(items) > 0 {
		nextKey, nextUploadID = items[len(items)-1].key, items[len(items)-1].uploadID
	}
	writeXML(w, http.StatusOK, listUploadsXML{
		Xmlns:              s3Namespace,
		Bucket:             bucket,
		Prefix:             encode(prefix),
		Delimiter:          encode(delimiter),
		KeyMarker:          encode(keyMarker),
		UploadIDMarker:     uploadIDMarker,
		NextKeyMarker:      encode(nextKey),
		NextUploadIDMarker: nextUploadID,
		MaxUploads:         maxUploads,
		IsTruncated:        truncated,
		EncodingType:       encoding,
		Uploads:            out,
		CommonPrefixes:     prefixes,
	})
	return nil
}

// beforeMultipartMarker reports whether (key, uploadID) sorts at or before the
// request's starting marker.
func beforeMultipartMarker(key, uploadID, keyMarker, uploadIDMarker string) bool {
	if keyMarker == "" {
		return false
	}
	if key < keyMarker {
		return true
	}
	if key > keyMarker {
		return false
	}
	if uploadIDMarker == "" {
		return true
	}
	return uploadID <= uploadIDMarker
}

func nonNegativeInt(raw string, def int, name string) (int, *contracts.S3Error) {
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, contracts.InvalidArgument(name + " must be a non-negative integer")
	}
	return n, nil
}

func positiveInt(raw string, def, max int, name string) (int, *contracts.S3Error) {
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, contracts.InvalidArgument(name + " must be an integer between 1 and " + strconv.Itoa(max))
	}
	return n, nil
}
