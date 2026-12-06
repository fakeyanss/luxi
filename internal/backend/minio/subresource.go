package minio

import (
	"context"
	"io"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// Lifecycle is the only bucket document forwarded. MinIO speaks S3, so the
// bytes can go out untouched instead of round-tripping through a typed model.

func (d *driver) SupportsBucketSubresource(name string) bool { return d.raw.Supports(name) }

func (d *driver) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	if !d.raw.Supports(name) {
		return contracts.BucketSubresourceResult{}, contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	return d.raw.Get(ctx, bucket)
}

func (d *driver) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, _ int64, contentType string) error {
	if !d.raw.Supports(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return contracts.InvalidRequest("unable to read the request body")
	}
	return d.raw.Put(ctx, bucket, data, contentType)
}

func (d *driver) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	if !d.raw.Supports(name) {
		return contracts.NotImplemented("the bucket subresource " + name + " is not supported by this backend")
	}
	return d.raw.Delete(ctx, bucket)
}
