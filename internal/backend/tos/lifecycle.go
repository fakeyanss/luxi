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

// GetBucketLifecycle reads the TOS lifecycle rules and renders them as the S3
// XML document the caller asked for.
func (d *driver) GetBucketLifecycle(ctx context.Context, bucket string) (contracts.BucketLifecycle, error) {
	out, err := d.client.GetBucketLifecycle(ctx, &tos.GetBucketLifecycleInput{Bucket: bucket})
	if err != nil {
		return contracts.BucketLifecycle{}, mapLifecycleError(err)
	}
	policy, err := decodeTOS(out.Rules)
	if err != nil {
		return contracts.BucketLifecycle{}, mapConversionError(err)
	}
	return contracts.BucketLifecycle{Body: lifecycle.EncodeS3(policy), ContentType: "application/xml"}, nil
}

// PutBucketLifecycle converts the S3 XML document into the TOS rule set.
func (d *driver) PutBucketLifecycle(ctx context.Context, bucket string, body io.Reader) error {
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
		return mapLifecycleError(err)
	}
	return nil
}

// DeleteBucketLifecycle clears the lifecycle rules.
func (d *driver) DeleteBucketLifecycle(ctx context.Context, bucket string) error {
	if _, err := d.client.DeleteBucketLifecycle(ctx, &tos.DeleteBucketLifecycleInput{Bucket: bucket}); err != nil {
		return mapLifecycleError(err)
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

func mapLifecycleError(err error) error {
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
