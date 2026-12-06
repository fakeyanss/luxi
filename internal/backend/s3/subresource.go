package s3

import (
	"context"
	"io"

	"github.com/fakeyanss/luxi/internal/backend/s3raw"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// Bucket configuration documents are forwarded byte-for-byte by s3raw; this
// file only adapts the backend's connection settings onto it.

func (b *Backend) forwarder() *s3raw.Forwarder {
	return &s3raw.Forwarder{
		Endpoint:  b.endpoint,
		Region:    b.region,
		AccessKey: b.accessKey,
		SecretKey: b.secretKey,
		HTTP:      b.httpClient,
	}
}

func (b *Backend) SupportsBucketSubresource(name string) bool {
	return b.forwarder().Supports(name)
}

func (b *Backend) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	if !b.SupportsBucketSubresource(name) {
		return contracts.BucketSubresourceResult{}, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	return b.forwarder().Get(ctx, bucket)
}

func (b *Backend) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, _ int64, contentType string) error {
	if !b.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	return b.forwarder().Put(ctx, bucket, data, contentType)
}

func (b *Backend) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	if !b.SupportsBucketSubresource(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	return b.forwarder().Delete(ctx, bucket)
}
