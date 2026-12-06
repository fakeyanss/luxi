package oss

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/signer"

	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	lifecycleSubresource = "lifecycle"
	maxDocumentSize      = 5 << 20
	documentType         = "application/xml"
)

// GetBucketLifecycle returns the lifecycle document verbatim.
func (d *driver) GetBucketLifecycle(ctx context.Context, bucket string) (contracts.BucketLifecycle, error) {
	out, err := d.client.InvokeOperation(ctx, lifecycleInput(http.MethodGet, bucket, nil))
	if err != nil {
		return contracts.BucketLifecycle{}, mapLifecycleError(err, bucket)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(io.LimitReader(out.Body, maxDocumentSize))
	if err != nil {
		return contracts.BucketLifecycle{}, contracts.InternalError("unable to read the upstream lifecycle document")
	}
	return contracts.BucketLifecycle{Body: body, ContentType: out.Headers.Get("Content-Type")}, nil
}

// PutBucketLifecycle stores the lifecycle document without parsing it.
func (d *driver) PutBucketLifecycle(ctx context.Context, bucket string, body io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(body, maxDocumentSize+1))
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	if len(data) > maxDocumentSize {
		return contracts.InvalidRequest("the lifecycle document is too large")
	}
	out, err := d.client.InvokeOperation(ctx, lifecycleInput(http.MethodPut, bucket, data))
	if err != nil {
		return mapLifecycleError(err, bucket)
	}
	out.Body.Close()
	return nil
}

// DeleteBucketLifecycle removes the lifecycle document.
func (d *driver) DeleteBucketLifecycle(ctx context.Context, bucket string) error {
	out, err := d.client.InvokeOperation(ctx, lifecycleInput(http.MethodDelete, bucket, nil))
	if err != nil {
		return mapLifecycleError(err, bucket)
	}
	out.Body.Close()
	return nil
}

// lifecycleInput builds the raw operation instead of calling the typed
// GetBucketLifecycle/PutBucketLifecycle: those decode the document into the
// fields the SDK version knows and drop everything else.
func lifecycleInput(method, bucket string, body []byte) *oss.OperationInput {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	name := bucket
	input := &oss.OperationInput{
		OpName:     method + "BucketLifecycle",
		Method:     method,
		Bucket:     &name,
		Body:       reader,
		Headers:    map[string]string{"Content-Type": documentType},
		Parameters: map[string]string{lifecycleSubresource: ""},
	}
	input.OpMetadata.Set(signer.SubResource, []string{lifecycleSubresource})
	return input
}

func mapLifecycleError(err error, bucket string) *contracts.S3Error {
	var serr *oss.ServiceError
	if errors.As(err, &serr) {
		switch {
		case serr.StatusCode == http.StatusNotFound && serr.Code == "NoSuchBucket":
			return contracts.NoSuchBucket(bucket)
		case serr.StatusCode == http.StatusNotFound:
			return contracts.NewS3Error("NoSuchLifecycleConfiguration", "the bucket lifecycle configuration does not exist", http.StatusNotFound)
		case serr.StatusCode == http.StatusForbidden:
			return contracts.AccessDenied("the upstream service denied access to the bucket lifecycle configuration")
		case serr.StatusCode == http.StatusNotImplemented:
			return contracts.NotImplemented("the upstream service does not support the bucket lifecycle configuration")
		}
	}
	return contracts.InternalError("the upstream lifecycle request failed")
}
