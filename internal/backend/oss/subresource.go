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
	// lifecycle is the only bucket document forwarded: ACL and bucket policy are
	// authorization, and tagging is consumed by upstream billing and lifecycle
	// rules, so neither can pass through without creating a second model.
	lifecycleSubresource = "lifecycle"

	maxDocumentSize = 5 << 20
)

func (d *driver) SupportsBucketSubresource(name string) bool { return name == lifecycleSubresource }

func (d *driver) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	if !d.SupportsBucketSubresource(name) {
		return contracts.BucketSubresourceResult{}, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	out, err := d.client.InvokeOperation(ctx, subresourceInput(http.MethodGet, bucket, nil, ""))
	if err != nil {
		return contracts.BucketSubresourceResult{}, mapSubresourceError(err, bucket)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(io.LimitReader(out.Body, maxDocumentSize))
	if err != nil {
		return contracts.BucketSubresourceResult{}, contracts.InternalError("unable to read the upstream lifecycle document")
	}
	return contracts.BucketSubresourceResult{Body: body, ContentType: out.Headers.Get("Content-Type")}, nil
}

func (d *driver) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, _ int64, contentType string) error {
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
	out, err := d.client.InvokeOperation(ctx, subresourceInput(http.MethodPut, bucket, data, contentType))
	if err != nil {
		return mapSubresourceError(err, bucket)
	}
	out.Body.Close()
	return nil
}

func (d *driver) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	if !d.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	out, err := d.client.InvokeOperation(ctx, subresourceInput(http.MethodDelete, bucket, nil, ""))
	if err != nil {
		return mapSubresourceError(err, bucket)
	}
	out.Body.Close()
	return nil
}

// subresourceInput builds the raw operation instead of calling
// GetBucketLifecycle/PutBucketLifecycle: those decode the document into a typed
// struct and re-encode it, dropping any element the SDK version does not know.
func subresourceInput(method, bucket string, body []byte, contentType string) *oss.OperationInput {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	if contentType == "" {
		contentType = "application/xml"
	}
	name := bucket
	input := &oss.OperationInput{
		OpName:     method + "BucketLifecycle",
		Method:     method,
		Bucket:     &name,
		Body:       reader,
		Headers:    map[string]string{"Content-Type": contentType},
		Parameters: map[string]string{lifecycleSubresource: ""},
	}
	input.OpMetadata.Set(signer.SubResource, []string{lifecycleSubresource})
	return input
}

func mapSubresourceError(err error, bucket string) *contracts.S3Error {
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
