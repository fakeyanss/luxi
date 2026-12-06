// Package s3 implements the generic S3 backend. Luxi fronts clients with
// the S3 protocol and forwards each operation to an upstream S3 service.
// The two trust chains are kept separate: client credentials are verified by
// the API layer and never reach this package, while every upstream request is
// signed with the backend's own static credentials by the AWS SDK.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/fakeyanss/luxi/internal/backend/sigv4http"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

const (
	defaultRegion       = "us-east-1"
	defaultClass        = "STANDARD"
	maxListKeys   int32 = 1000
)

// Backend is a stateless client for one upstream S3 service.
type Backend struct {
	client *awss3.Client
	cap    contracts.Capability

	// The typed SDK re-encodes a lifecycle document and drops what its model
	// does not know, so that one document goes out through the raw signer
	// instead. Embedding it also gives Backend the lifecycle methods.
	*sigv4http.Forwarder
}

// New builds an S3 client with the backend's own static credentials. No
// ambient credential chain (environment, shared files, IMDS) is consulted and
// no client-provided Authorization is propagated to the upstream service.
func New(cfg config.S3Backend) (*Backend, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return nil, errors.New("s3: endpoint is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("s3: invalid endpoint %q", endpoint)
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("s3: access_key and secret_key are required")
	}
	region := cfg.Region
	if region == "" {
		region = defaultRegion
	}

	awsCfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
	}
	client := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = cfg.ForcePathStyle
	})

	return &Backend{
		client: client,
		Forwarder: &sigv4http.Forwarder{
			Endpoint:  strings.TrimRight(endpoint, "/"),
			Region:    region,
			AccessKey: cfg.AccessKey,
			SecretKey: cfg.SecretKey,
			HTTP:      &http.Client{Timeout: 30 * time.Second},
		},
		cap: contracts.Capability{
			CreateBucket:  true,
			DeleteBucket:  true,
			Range:         true,
			Conditional:   true,
			Copy:          true,
			DeleteMulti:   true,
			Multipart:     true,
			ListDelimiter: true,
			PresignProxy:  false,
		},
	}, nil
}

func (b *Backend) Capability() contracts.Capability { return b.cap }

func (b *Backend) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	out, err := b.client.ListBuckets(ctx, &awss3.ListBucketsInput{})
	if err != nil {
		return nil, mapError(err, opOther)
	}
	buckets := make([]contracts.Bucket, 0, len(out.Buckets))
	for _, item := range out.Buckets {
		buckets = append(buckets, contracts.Bucket{
			Name:         aws.ToString(item.Name),
			CreationDate: aws.ToTime(item.CreationDate),
		})
	}
	return buckets, nil
}

func (b *Backend) CreateBucket(ctx context.Context, bucket string) error {
	_, err := b.client.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		return mapError(err, opCreateBucket)
	}
	return nil
}

func (b *Backend) HeadBucket(ctx context.Context, bucket string) error {
	_, err := b.client.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		return mapError(err, opBucket)
	}
	return nil
}

func (b *Backend) DeleteBucket(ctx context.Context, bucket string) error {
	_, err := b.client.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		return mapError(err, opDeleteBucket)
	}
	return nil
}

func (b *Backend) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	in := &awss3.ListObjectsV2Input{Bucket: aws.String(req.Bucket)}
	if req.Prefix != "" {
		in.Prefix = aws.String(req.Prefix)
	}
	if req.Delimiter != "" {
		in.Delimiter = aws.String(req.Delimiter)
	}
	if req.StartAfter != "" {
		in.StartAfter = aws.String(req.StartAfter)
	}
	if req.ContinuationToken != "" {
		in.ContinuationToken = aws.String(req.ContinuationToken)
	}
	if req.MaxKeys > 0 {
		maxKeys := int32(req.MaxKeys)
		if maxKeys > maxListKeys {
			maxKeys = maxListKeys
		}
		in.MaxKeys = maxKeys
	}

	out, err := b.client.ListObjectsV2(ctx, in)
	if err != nil {
		return contracts.ListObjectsResult{}, mapError(err, opBucket)
	}

	result := contracts.ListObjectsResult{
		Objects:               make([]contracts.Object, 0, len(out.Contents)),
		CommonPrefixes:        make([]string, 0, len(out.CommonPrefixes)),
		IsTruncated:           out.IsTruncated,
		NextContinuationToken: aws.ToString(out.NextContinuationToken),
	}
	for _, item := range out.Contents {
		result.Objects = append(result.Objects, contracts.Object{
			Key:          aws.ToString(item.Key),
			LastModified: aws.ToTime(item.LastModified),
			ETag:         aws.ToString(item.ETag),
			Size:         item.Size,
			StorageClass: valueOr(string(item.StorageClass), defaultClass),
		})
	}
	for _, item := range out.CommonPrefixes {
		result.CommonPrefixes = append(result.CommonPrefixes, aws.ToString(item.Prefix))
	}
	return result, nil
}

func (b *Backend) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	out, err := b.client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return contracts.ObjectInfo{}, mapError(err, opObject)
	}
	return makeObjectInfo(key, aws.ToString(out.ETag), aws.ToString(out.ContentType), "",
		out.Metadata, string(out.StorageClass), out.ContentLength, aws.ToTime(out.LastModified)), nil
}

func (b *Backend) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	in := &awss3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}
	if spec := req.Range; spec != nil {
		in.Range = aws.String(formatRange(spec))
	}
	if req.IfMatch != "" {
		in.IfMatch = aws.String(req.IfMatch)
	}
	if req.IfNoneMatch != "" {
		in.IfNoneMatch = aws.String(req.IfNoneMatch)
	}
	if req.IfModifiedSince != nil {
		in.IfModifiedSince = req.IfModifiedSince
	}
	if req.IfUnmodifiedSince != nil {
		in.IfUnmodifiedSince = req.IfUnmodifiedSince
	}

	out, err := b.client.GetObject(ctx, in)
	if err != nil {
		return contracts.GetObjectResult{}, mapError(err, opObject)
	}
	info := makeObjectInfo(key, aws.ToString(out.ETag), aws.ToString(out.ContentType), "",
		out.Metadata, string(out.StorageClass), out.ContentLength, aws.ToTime(out.LastModified))
	// The SDK returns the upstream response body as a stream; it is handed to
	// the caller untouched so large objects are never buffered in memory.
	return contracts.GetObjectResult{
		Info:         info,
		Body:         out.Body,
		ContentRange: aws.ToString(out.ContentRange),
	}, nil
}

func (b *Backend) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	in := &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: body}
	if opts.ContentType != "" {
		in.ContentType = aws.String(opts.ContentType)
	}
	if opts.ContentMD5 != "" {
		in.ContentMD5 = aws.String(opts.ContentMD5)
	}
	if len(opts.UserMeta) > 0 {
		in.Metadata = cloneMeta(opts.UserMeta)
	}
	if opts.StorageClass != "" {
		in.StorageClass = types.StorageClass(opts.StorageClass)
	}
	size := opts.ContentLength
	if size <= 0 {
		size = readerSize(body)
	}
	if size > 0 {
		in.ContentLength = size
	}

	out, err := b.client.PutObject(ctx, in, streamingOptions(body)...)
	if err != nil {
		return contracts.ObjectInfo{}, mapError(err, opObject)
	}
	return makeObjectInfo(key, aws.ToString(out.ETag), opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, size, time.Now()), nil
}

func (b *Backend) DeleteObject(ctx context.Context, bucket, key string) error {
	_, err := b.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return mapError(err, opObject)
	}
	return nil
}

// CopyObject asks the upstream service to perform a server-side copy. The
// source object is never streamed through luxi, and copy-source conditions are
// enforced by the upstream service.
func (b *Backend) CopyObject(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string, opts contracts.CopyObjectOptions) (contracts.ObjectInfo, error) {
	in := &awss3.CopyObjectInput{
		Bucket:     aws.String(dstBucket),
		Key:        aws.String(dstKey),
		CopySource: aws.String(copySource(srcBucket, srcKey)),
	}
	if opts.ReplaceMetadata {
		in.MetadataDirective = types.MetadataDirectiveReplace
		if opts.ContentType != "" {
			in.ContentType = aws.String(opts.ContentType)
		}
		if len(opts.UserMeta) > 0 {
			in.Metadata = cloneMeta(opts.UserMeta)
		}
	} else {
		// COPY is the upstream default; set it explicitly for clarity.
		in.MetadataDirective = types.MetadataDirectiveCopy
	}
	if opts.StorageClass != "" {
		in.StorageClass = types.StorageClass(opts.StorageClass)
	}
	if opts.IfMatch != "" {
		in.CopySourceIfMatch = aws.String(opts.IfMatch)
	}
	if opts.IfNoneMatch != "" {
		in.CopySourceIfNoneMatch = aws.String(opts.IfNoneMatch)
	}
	if opts.IfModifiedSince != nil {
		in.CopySourceIfModifiedSince = opts.IfModifiedSince
	}
	if opts.IfUnmodifiedSince != nil {
		in.CopySourceIfUnmodifiedSince = opts.IfUnmodifiedSince
	}

	out, err := b.client.CopyObject(ctx, in)
	if err != nil {
		return contracts.ObjectInfo{}, mapError(err, opObject)
	}
	etag, modTime := "", time.Now()
	if result := out.CopyObjectResult; result != nil {
		etag = aws.ToString(result.ETag)
		modTime = aws.ToTime(result.LastModified)
	}
	info := makeObjectInfo(dstKey, etag, "", "", nil, "", 0, modTime)
	if opts.ReplaceMetadata {
		info.ContentType = opts.ContentType
		info.ContentMD5 = opts.ContentMD5
		info.UserMeta = cloneMeta(opts.UserMeta)
		info.StorageClass = valueOr(opts.StorageClass, defaultClass)
	}
	return info, nil
}

func (b *Backend) CreateMultipartUpload(ctx context.Context, bucket, key string, opts contracts.PutObjectOptions) (contracts.MultipartUpload, error) {
	in := &awss3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key)}
	if opts.ContentType != "" {
		in.ContentType = aws.String(opts.ContentType)
	}
	if len(opts.UserMeta) > 0 {
		in.Metadata = cloneMeta(opts.UserMeta)
	}
	if opts.StorageClass != "" {
		in.StorageClass = types.StorageClass(opts.StorageClass)
	}
	out, err := b.client.CreateMultipartUpload(ctx, in)
	if err != nil {
		return contracts.MultipartUpload{}, mapError(err, opObject)
	}
	return contracts.MultipartUpload{
		UploadID:  aws.ToString(out.UploadId),
		Key:       valueOr(aws.ToString(out.Key), key),
		Initiated: time.Now(),
	}, nil
}

func (b *Backend) UploadPart(ctx context.Context, bucket, key, uploadID string, partNumber int, body io.Reader) (contracts.Part, error) {
	size := readerSize(body)
	in := &awss3.UploadPartInput{
		Bucket:        aws.String(bucket),
		Key:           aws.String(key),
		UploadId:      aws.String(uploadID),
		PartNumber:    int32(partNumber),
		Body:          body,
		ContentLength: size,
	}
	out, err := b.client.UploadPart(ctx, in, streamingOptions(body)...)
	if err != nil {
		return contracts.Part{}, mapError(err, opObject)
	}
	return contracts.Part{
		PartNumber:   partNumber,
		Size:         size,
		ETag:         aws.ToString(out.ETag),
		LastModified: time.Now(),
	}, nil
}

func (b *Backend) CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []contracts.CompletePart) (contracts.ObjectInfo, error) {
	completed := make([]types.CompletedPart, 0, len(parts))
	for _, part := range parts {
		completed = append(completed, types.CompletedPart{
			PartNumber: int32(part.PartNumber),
			ETag:       aws.String(part.ETag),
		})
	}
	in := &awss3.CompleteMultipartUploadInput{
		Bucket:          aws.String(bucket),
		Key:             aws.String(key),
		UploadId:        aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	}
	out, err := b.client.CompleteMultipartUpload(ctx, in)
	if err != nil {
		return contracts.ObjectInfo{}, mapError(err, opObject)
	}
	return makeObjectInfo(key, aws.ToString(out.ETag), "", "", nil, "", 0, time.Now()), nil
}

func (b *Backend) AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error {
	_, err := b.client.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{
		Bucket:   aws.String(bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	if err != nil {
		return mapError(err, opObject)
	}
	return nil
}

func (b *Backend) ListParts(ctx context.Context, bucket, key, uploadID string) (contracts.ListPartsResult, error) {
	out, err := b.client.ListParts(ctx, &awss3.ListPartsInput{
		Bucket:   aws.String(bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	if err != nil {
		return contracts.ListPartsResult{}, mapError(err, opObject)
	}
	result := contracts.ListPartsResult{
		UploadID:    valueOr(aws.ToString(out.UploadId), uploadID),
		Key:         valueOr(aws.ToString(out.Key), key),
		IsTruncated: out.IsTruncated,
		Parts:       make([]contracts.Part, 0, len(out.Parts)),
	}
	for _, part := range out.Parts {
		result.Parts = append(result.Parts, contracts.Part{
			PartNumber:   int(part.PartNumber),
			Size:         part.Size,
			ETag:         aws.ToString(part.ETag),
			LastModified: aws.ToTime(part.LastModified),
		})
	}
	return result, nil
}

func (b *Backend) ListMultipartUploads(ctx context.Context, bucket string) ([]contracts.MultipartUpload, error) {
	out, err := b.client.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
	if err != nil {
		return nil, mapError(err, opBucket)
	}
	uploads := make([]contracts.MultipartUpload, 0, len(out.Uploads))
	for _, item := range out.Uploads {
		uploads = append(uploads, contracts.MultipartUpload{
			UploadID:  aws.ToString(item.UploadId),
			Key:       aws.ToString(item.Key),
			Initiated: aws.ToTime(item.Initiated),
		})
	}
	return uploads, nil
}

// makeObjectInfo normalizes upstream metadata into the contract DTO.
func makeObjectInfo(key, etag, contentType, contentMD5 string, metadata map[string]string,
	storageClass string, size int64, modTime time.Time) contracts.ObjectInfo {
	return contracts.ObjectInfo{
		Key:          key,
		ETag:         etag,
		ContentType:  contentType,
		ContentMD5:   contentMD5,
		UserMeta:     cloneMeta(metadata),
		StorageClass: valueOr(storageClass, defaultClass),
		Size:         size,
		ModTime:      modTime,
	}
}

func cloneMeta(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// formatRange maps the normalized range onto the S3 Range header value. A
// negative End means "through the last byte"; Suffix carries the byte count.
func formatRange(spec *contracts.RangeSpec) string {
	if spec.Suffix {
		return fmt.Sprintf("bytes=-%d", spec.End)
	}
	if spec.End < 0 {
		return fmt.Sprintf("bytes=%d-", spec.Start)
	}
	return fmt.Sprintf("bytes=%d-%d", spec.Start, spec.End)
}

// copySource builds the URL-encoded x-amz-copy-source value. The SDK does not
// encode this header itself.
func copySource(bucket, key string) string {
	segments := strings.Split(key, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return "/" + url.PathEscape(bucket) + "/" + strings.Join(segments, "/")
}

// streamingOptions keeps a non-seekable request body streaming. The SDK's
// default SigV4 middleware rewinds the body to compute a payload SHA256,
// which fails for an HTTP request stream. UNSIGNED-PAYLOAD avoids the rewind
// and is accepted by AWS S3 over HTTPS as well as by the S3-compatible clouds
// that reject aws-chunked. Expect: 100-continue is disabled because several
// S3-compatible endpoints do not implement it. Seekable bodies (the unit-test
// and in-process callers) keep the normal signed-payload path.
func streamingOptions(body io.Reader) []func(*awss3.Options) {
	if _, ok := body.(io.Seeker); ok {
		return nil
	}
	return []func(*awss3.Options){func(o *awss3.Options) {
		o.APIOptions = append(o.APIOptions, v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)
		o.ContinueHeaderThresholdBytes = -1
	}}
}

// readerSize reports a known payload length when the reader exposes one. A
// pure stream with no declared length returns 0; SDK uploads do not buffer the
// payload, so no other size can be known before the call.
func readerSize(r io.Reader) int64 {
	if r == nil {
		return 0
	}
	switch v := r.(type) {
	case interface{ Len() int }:
		n := int64(v.Len())
		if n >= 0 {
			return n
		}
	case interface{ Size() int64 }:
		n := v.Size()
		if n >= 0 {
			return n
		}
	}
	return 0
}

var _ contracts.StorageBackend = (*Backend)(nil)
