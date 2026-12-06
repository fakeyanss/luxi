package native

import (
	"context"
	"io"

	"github.com/fakeyanss/luxi/internal/contracts"
)

// primitives is the private narrow contract implemented by each provider's
// SDK wrapper. It is an implementation detail of Adapt, not a second backend
// interface: these eleven operations cannot be derived generically.
type primitives interface {
	Name() string
	Capability() contracts.Capability

	ListBuckets(ctx context.Context) ([]contracts.Bucket, error)
	CreateBucket(ctx context.Context, bucket string) error
	HeadBucket(ctx context.Context, bucket string) error
	DeleteBucket(ctx context.Context, bucket string) error

	ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error)
	HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error)
	GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error)
	PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error)
	DeleteObject(ctx context.Context, bucket, key string) error
}

// lifecycleDriver is the optional capability behind
// contracts.BucketLifecycleBackend: a driver that can store bucket lifecycle
// rules in its provider's own control plane.
type lifecycleDriver interface {
	GetBucketLifecycle(ctx context.Context, bucket string) (contracts.BucketLifecycle, error)
	PutBucketLifecycle(ctx context.Context, bucket string, body io.Reader) error
	DeleteBucketLifecycle(ctx context.Context, bucket string) error
}

// adapter implements contracts.StorageBackend on top of primitives.
type adapter struct {
	p    primitives
	cap  contracts.Capability
	life lifecycleDriver // nil when the driver cannot store bucket lifecycle rules
}

// Adapt wraps an SDK wrapper into the full contracts.StorageBackend.
// Copy, DeleteObjects and multipart are derived here from plain object
// operations, so every native provider gets identical S3 semantics without
// reimplementing them per SDK.
func Adapt(p primitives) contracts.StorageBackend {
	if p == nil {
		panic("native: nil primitives")
	}
	cap := p.Capability()
	cap.Copy = true
	cap.DeleteMulti = true
	cap.Multipart = true
	cap.PresignProxy = false
	life, _ := p.(lifecycleDriver)
	return &adapter{p: p, cap: cap, life: life}
}

func (b *adapter) Capability() contracts.Capability { return b.cap }

func (b *adapter) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	return b.p.ListBuckets(ctx)
}
func (b *adapter) CreateBucket(ctx context.Context, bucket string) error {
	return b.p.CreateBucket(ctx, bucket)
}
func (b *adapter) HeadBucket(ctx context.Context, bucket string) error {
	return b.p.HeadBucket(ctx, bucket)
}
func (b *adapter) DeleteBucket(ctx context.Context, bucket string) error {
	return b.p.DeleteBucket(ctx, bucket)
}

// ListObjects hides luxi's internal multipart staging area from clients.
func (b *adapter) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	out, err := b.p.ListObjects(ctx, req)
	if err != nil {
		return out, err
	}
	out.Objects = filterObjects(out.Objects)
	out.CommonPrefixes = filterPrefixes(out.CommonPrefixes)
	return out, nil
}

func (b *adapter) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	return b.p.HeadObject(ctx, bucket, key)
}
func (b *adapter) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	return b.p.GetObject(ctx, bucket, key, req)
}
func (b *adapter) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	return b.p.PutObject(ctx, bucket, key, body, opts)
}
func (b *adapter) DeleteObject(ctx context.Context, bucket, key string) error {
	return b.p.DeleteObject(ctx, bucket, key)
}

// CopyObject performs a streaming copy. Conditions are enforced by the
// provider's conditional GET, so a failed precondition never produces a
// destination object. When ReplaceMetadata is false the source metadata is
// carried over.
func (b *adapter) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, opts contracts.CopyObjectOptions) (contracts.ObjectInfo, error) {
	src, err := b.p.GetObject(ctx, srcBucket, srcKey, contracts.GetObjectRequest{})
	if err != nil {
		return contracts.ObjectInfo{}, err
	}
	defer src.Body.Close()
	if serr := CheckConditions(src.Info, opts.IfMatch, opts.IfNoneMatch, opts.IfModifiedSince, opts.IfUnmodifiedSince); serr != nil {
		return contracts.ObjectInfo{}, serr
	}

	putOpts := opts.PutObjectOptions
	if !opts.ReplaceMetadata {
		putOpts.ContentType = ValueOr(src.Info.ContentType, putOpts.ContentType)
		putOpts.UserMeta = CloneMeta(src.Info.UserMeta)
		putOpts.StorageClass = ValueOr(src.Info.StorageClass, putOpts.StorageClass)
		putOpts.ContentLength = src.Info.Size
	}
	return b.p.PutObject(ctx, dstBucket, dstKey, src.Body, putOpts)
}

var _ contracts.StorageBackend = (*adapter)(nil)

// The lifecycle methods satisfy contracts.BucketLifecycleBackend for every
// native backend: drivers without lifecycle support answer 501 here, so the API
// layer only has to look at whether the interface is implemented.

func (b *adapter) GetBucketLifecycle(ctx context.Context, bucket string) (contracts.BucketLifecycle, error) {
	if b.life == nil {
		return contracts.BucketLifecycle{}, contracts.NotImplemented("the bucket lifecycle is not supported by this backend")
	}
	return b.life.GetBucketLifecycle(ctx, bucket)
}

func (b *adapter) PutBucketLifecycle(ctx context.Context, bucket string, body io.Reader) error {
	if b.life == nil {
		return contracts.NotImplemented("the bucket lifecycle is not supported by this backend")
	}
	return b.life.PutBucketLifecycle(ctx, bucket, body)
}

func (b *adapter) DeleteBucketLifecycle(ctx context.Context, bucket string) error {
	if b.life == nil {
		return contracts.NotImplemented("the bucket lifecycle is not supported by this backend")
	}
	return b.life.DeleteBucketLifecycle(ctx, bucket)
}
