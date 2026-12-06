package s3

import (
	"context"
	"io"

	"github.com/fakeyanss/luxi/internal/backend/sigv4http"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// The lifecycle document is forwarded byte-for-byte by sigv4http; this file only
// adapts the backend's connection settings onto it.

func (b *Backend) forwarder() *sigv4http.Forwarder {
	return &sigv4http.Forwarder{
		Endpoint:  b.endpoint,
		Region:    b.region,
		AccessKey: b.accessKey,
		SecretKey: b.secretKey,
		HTTP:      b.httpClient,
	}
}

func (b *Backend) GetBucketLifecycle(ctx context.Context, bucket string) (contracts.BucketLifecycle, error) {
	return b.forwarder().GetBucketLifecycle(ctx, bucket)
}

func (b *Backend) PutBucketLifecycle(ctx context.Context, bucket string, body io.Reader) error {
	return b.forwarder().PutBucketLifecycle(ctx, bucket, body)
}

func (b *Backend) DeleteBucketLifecycle(ctx context.Context, bucket string) error {
	return b.forwarder().DeleteBucketLifecycle(ctx, bucket)
}
