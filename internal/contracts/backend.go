// Package contracts defines the boundary between the protocol layer and
// storage backends. Backends never see HTTP; the API layer never sees backend
// implementation details.
package contracts

import (
	"context"
	"io"
	"time"
)

// Capability describes what a backend can actually do. The API layer must
// return 501 instead of pretending success for unsupported operations.
type Capability struct {
	CreateBucket  bool
	DeleteBucket  bool
	Range         bool
	Conditional   bool
	Copy          bool
	DeleteMulti   bool
	Multipart     bool
	ListDelimiter bool
	PresignProxy  bool
	// ConditionalWrite reports whether PutObject honours If-Match and
	// If-None-Match: * atomically.
	ConditionalWrite bool
}

// Bucket is a backend-visible bucket.
type Bucket struct {
	Name         string
	CreationDate time.Time
}

// Object is one entry in a ListObjects response.
type Object struct {
	Key          string
	LastModified time.Time
	ETag         string
	Size         int64
	StorageClass string
}

// ListObjectsRequest is the normalized v2 list request.
type ListObjectsRequest struct {
	Bucket            string
	Prefix            string
	Delimiter         string
	ContinuationToken string
	StartAfter        string
	MaxKeys           int
}

// ListObjectsResult is the normalized list response.
type ListObjectsResult struct {
	Objects               []Object
	CommonPrefixes        []string
	IsTruncated           bool
	NextContinuationToken string
}

// ObjectInfo is metadata returned by Head/Get/Put.
type ObjectInfo struct {
	Key          string
	ETag         string
	ContentType  string
	ContentMD5   string
	UserMeta     map[string]string
	StorageClass string
	Size         int64
	ModTime      time.Time
	Dir          bool
	// Hashed is true when the key had to be mapped to a hash fallback path;
	// the original key is then persisted in metadata for listing.
	Hashed bool
}

// RangeSpec represents a single byte range.
type RangeSpec struct {
	Start  int64
	End    int64
	Suffix bool
}

// GetObjectRequest carries conditional and range parameters.
type GetObjectRequest struct {
	Range             *RangeSpec
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   *time.Time
	IfUnmodifiedSince *time.Time
}

// GetObjectResult carries the stream and the headers needed to serialize it.
type GetObjectResult struct {
	Info         ObjectInfo
	Body         io.ReadCloser
	ContentRange string
}

// PutObjectOptions carries request headers worth persisting.
// ContentLength is the decoded payload length when the client supplied one;
// zero means the length is unknown and the backend must use chunked transfer
// or another streaming-safe strategy. It is never the aws-chunked wire length.
type PutObjectOptions struct {
	ContentType   string
	ContentMD5    string
	UserMeta      map[string]string
	StorageClass  string
	ContentLength int64
	// IfMatch / IfNoneMatch are conditional-write preconditions. IfNoneMatch
	// only accepts "*", meaning "create only when the key does not exist".
	IfMatch     string
	IfNoneMatch string
}

// CopyObjectOptions carries the copy-source conditions and metadata
// directive. When ReplaceMetadata is false, source metadata is preserved.
type CopyObjectOptions struct {
	PutObjectOptions
	ReplaceMetadata   bool
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   *time.Time
	IfUnmodifiedSince *time.Time
}

// MultipartUpload describes an in-progress upload.
type MultipartUpload struct {
	UploadID  string
	Key       string
	Initiated time.Time
}

// Part describes one completed part.
type Part struct {
	PartNumber   int
	Size         int64
	ETag         string
	LastModified time.Time
}

// CompletePart is the client-provided part manifest for CompleteMultipartUpload.
type CompletePart struct {
	PartNumber int
	ETag       string
}

// ListPartsResult is a page of uploaded parts.
type ListPartsResult struct {
	UploadID    string
	Key         string
	Parts       []Part
	IsTruncated bool
}

// BucketLifecycle is the lifecycle document a backend returned for a bucket.
type BucketLifecycle struct {
	Body        []byte
	ContentType string
}

// BucketLifecycleBackend is the optional interface for backends that store
// bucket lifecycle rules in their own control plane. Implementing it is the
// capability: a backend without it answers 501. Lifecycle is the only bucket
// document luxi forwards (acl, policy and tagging are refused on purpose), so
// the interface names it directly instead of taking a subresource argument.
type BucketLifecycleBackend interface {
	GetBucketLifecycle(ctx context.Context, bucket string) (BucketLifecycle, error)
	PutBucketLifecycle(ctx context.Context, bucket string, body io.Reader) error
	DeleteBucketLifecycle(ctx context.Context, bucket string) error
}

// StorageBackend is the interface every backend implements.
type StorageBackend interface {
	Capability() Capability

	ListBuckets(ctx context.Context) ([]Bucket, error)
	CreateBucket(ctx context.Context, bucket string) error
	HeadBucket(ctx context.Context, bucket string) error
	DeleteBucket(ctx context.Context, bucket string) error

	ListObjects(ctx context.Context, req ListObjectsRequest) (ListObjectsResult, error)
	HeadObject(ctx context.Context, bucket, key string) (ObjectInfo, error)
	GetObject(ctx context.Context, bucket, key string, req GetObjectRequest) (GetObjectResult, error)
	PutObject(ctx context.Context, bucket, key string, body io.Reader, opts PutObjectOptions) (ObjectInfo, error)
	DeleteObject(ctx context.Context, bucket, key string) error
	CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, opts CopyObjectOptions) (ObjectInfo, error)

	CreateMultipartUpload(ctx context.Context, bucket, key string, opts PutObjectOptions) (MultipartUpload, error)
	UploadPart(ctx context.Context, bucket, key, uploadID string, partNumber int, body io.Reader) (Part, error)
	CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []CompletePart) (ObjectInfo, error)
	AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error
	ListParts(ctx context.Context, bucket, key, uploadID string) (ListPartsResult, error)
	ListMultipartUploads(ctx context.Context, bucket string) ([]MultipartUpload, error)
}
