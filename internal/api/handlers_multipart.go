package api

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/routing"
)

func (h *Handler) createMultipart(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key string) *contracts.S3Error {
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
	n, err := strconv.Atoi(q.Get("partNumber"))
	if err != nil || n < 1 || n > 10000 {
		return contracts.InvalidArgument("partNumber must be an integer between 1 and 10000")
	}
	body := limitBody(r.Body, h.current().Config.Server.MaxBodySize, requestContentLength(r))
	part, err := target.Backend.UploadPart(r.Context(), bucket, key, uploadID, n, body)
	if err != nil {
		return contracts.MapError(err)
	}
	w.Header().Set("ETag", part.ETag)
	state.key = key
	w.WriteHeader(http.StatusOK)
	return nil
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

func (h *Handler) listParts(w http.ResponseWriter, r *http.Request, state *requestState, target routing.Target, bucket, key, uploadID string) *contracts.S3Error {
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	result, err := target.Backend.ListParts(r.Context(), bucket, key, uploadID)
	if err != nil {
		return contracts.MapError(err)
	}
	parts := make([]partXML, 0, len(result.Parts))
	for _, p := range result.Parts {
		parts = append(parts, partXML{PartNumber: p.PartNumber, ETag: p.ETag, Size: p.Size, LastModified: s3Time(p.LastModified)})
	}
	state.key = key
	writeXML(w, http.StatusOK, listPartsXML{Xmlns: s3Namespace, Bucket: bucket, Key: key, UploadID: uploadID, Parts: parts})
	return nil
}

func (h *Handler) listMultipartUploads(w http.ResponseWriter, r *http.Request, state *requestState, bucket string) *contracts.S3Error {
	target, serr := h.resolve(bucket, state, false)
	if serr != nil {
		return serr
	}
	if !target.Backend.Capability().Multipart {
		return contracts.NotImplemented("multipart uploads are not supported by this backend")
	}
	uploads, err := target.Backend.ListMultipartUploads(r.Context(), bucket)
	if err != nil {
		return contracts.MapError(err)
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
