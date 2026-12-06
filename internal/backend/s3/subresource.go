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
	return b.forwarder().SupportsBucketSubresource(name)
}

func (b *Backend) GetBucketSubresource(ctx context.Context, bucket, name string) (contracts.BucketSubresourceResult, error) {
	return b.forwarder().GetBucketSubresource(ctx, bucket, name)
}

func (b *Backend) PutBucketSubresource(ctx context.Context, bucket, name string, body io.Reader, contentLength int64, contentType string) error {
	return b.forwarder().PutBucketSubresource(ctx, bucket, name, body, contentLength, contentType)
}

func (b *Backend) DeleteBucketSubresource(ctx context.Context, bucket, name string) error {
	return b.forwarder().DeleteBucketSubresource(ctx, bucket, name)
}
