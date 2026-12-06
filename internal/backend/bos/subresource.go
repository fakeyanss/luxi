package bos

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/baidubce/bce-sdk-go/bce"
	"github.com/baidubce/bce-sdk-go/services/bos/api"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/lifecycle"
)

const (
	lifecycleSubresource = "lifecycle"
	maxDocumentSize      = 5 << 20
)

// SupportsBucketSubresource reports whether BOS can hold the named bucket
// configuration. Only lifecycle is converted; the rest is refused upstream.
func (d *driver) SupportsBucketSubresource(name string) bool {
	return name == lifecycleSubresource
}

// GetBucketSubresource reads the BOS JSON lifecycle document and returns it as
// the S3 XML document the caller asked for.
func (d *driver) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	if !d.SupportsBucketSubresource(name) {
		return contracts.BucketSubresourceResult{}, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	req := &api.BosRequest{}
	req.SetUri("/" + bucket)
	req.SetMethod(http.MethodGet)
	req.SetParam(lifecycleSubresource, "")
	req.SetBucket(bucket)
	resp := &api.BosResponse{}
	if err := api.SendRequest(d.client, req, resp, d.bosContext(ctx)); err != nil {
		return contracts.BucketSubresourceResult{}, mapSubresourceError(err)
	}
	defer resp.Body().Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body(), maxDocumentSize))
	if err != nil {
		return contracts.BucketSubresourceResult{}, contracts.InternalError("unable to read the upstream lifecycle document")
	}
	policy, err := decodeBOS(bucket, data)
	if err != nil {
		return contracts.BucketSubresourceResult{}, mapConversionError(err)
	}
	return contracts.BucketSubresourceResult{Body: lifecycle.EncodeS3(policy), ContentType: "application/xml"}, nil
}

// PutBucketSubresource converts the S3 XML document into the BOS JSON document.
func (d *driver) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, _ int64, _ string) error {
	if !d.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	data, err := io.ReadAll(io.LimitReader(body, maxDocumentSize+1))
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	if len(data) > maxDocumentSize {
		return contracts.InvalidRequest("the lifecycle document is too large")
	}
	policy, err := lifecycle.DecodeS3(data)
	if err != nil {
		return mapConversionError(err)
	}
	encoded, err := encodeBOS(policy, bucket)
	if err != nil {
		return mapConversionError(err)
	}
	payload, err := bce.NewBodyFromBytes(encoded)
	if err != nil {
		return contracts.InternalError("unable to build the upstream lifecycle document")
	}
	if err := api.PutBucketLifecycle(d.client, bucket, payload, d.bosContext(ctx)); err != nil {
		return mapSubresourceError(err)
	}
	return nil
}

// DeleteBucketSubresource clears the lifecycle rules.
func (d *driver) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	if !d.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	if err := api.DeleteBucketLifecycle(d.client, bucket, d.bosContext(ctx)); err != nil {
		return mapSubresourceError(err)
	}
	return nil
}

func (d *driver) bosContext(ctx context.Context) *api.BosContext {
	return &api.BosContext{Ctx: ctx, PathStyleEnable: true, ApiVersion: api.API_VERSION_V1}
}

// mapConversionError turns a document that cannot cross the protocol boundary
// into a 501: the request is valid S3, this backend just cannot store it.
func mapConversionError(err error) error {
	if lifecycle.IsUnsupported(err) {
		return contracts.NotImplemented(err.Error())
	}
	return contracts.InvalidRequest(err.Error())
}

func mapSubresourceError(err error) error {
	var se *bce.BceServiceError
	if !errors.As(err, &se) {
		return contracts.InternalError("the upstream lifecycle request failed")
	}
	switch se.Code {
	case "NoSuchBucket":
		return contracts.NoSuchBucket("")
	case "NoLifecycleConfiguration":
		return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", http.StatusNotFound)
	case "AccessDenied":
		return contracts.AccessDenied("the upstream service denied access to the bucket lifecycle configuration")
	}
	switch se.StatusCode {
	case http.StatusNotFound:
		return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", http.StatusNotFound)
	case http.StatusForbidden:
		return contracts.AccessDenied("the upstream service denied access to the bucket lifecycle configuration")
	}
	return contracts.NewS3Error("InternalError", "the upstream service rejected the lifecycle request", se.StatusCode)
}
