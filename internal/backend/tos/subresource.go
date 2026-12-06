package tos

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/volcengine/ve-tos-golang-sdk/v2/tos"

	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/fakeyanss/luxi/internal/lifecycle"
)

const (
	lifecycleSubresource = "lifecycle"
	maxDocumentSize      = 5 << 20
)

// SupportsBucketSubresource reports whether TOS can hold the named bucket
// configuration. Only lifecycle is converted; the rest is refused upstream.
func (d *driver) SupportsBucketSubresource(name string) bool {
	return name == lifecycleSubresource
}

// GetBucketSubresource reads the TOS lifecycle rules and renders them as the S3
// XML document the caller asked for.
func (d *driver) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	if !d.SupportsBucketSubresource(name) {
		return contracts.BucketSubresourceResult{}, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	out, err := d.client.GetBucketLifecycle(ctx, &tos.GetBucketLifecycleInput{Bucket: bucket})
	if err != nil {
		return contracts.BucketSubresourceResult{}, mapSubresourceError(err)
	}
	policy, err := decodeTOS(out.Rules)
	if err != nil {
		return contracts.BucketSubresourceResult{}, mapConversionError(err)
	}
	return contracts.BucketSubresourceResult{Body: lifecycle.EncodeS3(policy), ContentType: "application/xml"}, nil
}

// PutBucketSubresource converts the S3 XML document into the TOS rule set.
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
	rules, err := encodeTOS(policy)
	if err != nil {
		return mapConversionError(err)
	}
	if _, err := d.client.PutBucketLifecycle(ctx, &tos.PutBucketLifecycleInput{Bucket: bucket, Rules: rules}); err != nil {
		return mapSubresourceError(err)
	}
	return nil
}

// DeleteBucketSubresource clears the lifecycle rules.
func (d *driver) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	if !d.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	if _, err := d.client.DeleteBucketLifecycle(ctx, &tos.DeleteBucketLifecycleInput{Bucket: bucket}); err != nil {
		return mapSubresourceError(err)
	}
	return nil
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
	var se *tos.TosServerError
	if !errors.As(err, &se) {
		return contracts.InternalError("the upstream lifecycle request failed")
	}
	switch se.Code {
	case "NoSuchBucket":
		return contracts.NoSuchBucket("")
	case "NoSuchLifecycleConfiguration":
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
