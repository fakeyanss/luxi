// Package oss implements the native Aliyun OSS protocol driver using the
// official github.com/aliyun/alibabacloud-oss-go-sdk-v2 SDK. Requests are
// signed with OSS V4 signatures and carry OSS-native headers; no S3-compatible
// endpoint or S3 signing is involved.
package oss

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// driver maps the Aliyun OSS SDK onto the primitive operations consumed by native.Adapt.
type driver struct {
	client *oss.Client
}

// New constructs an OSS client with the backend's own static credentials. No
// ambient credential chain (ECS RAM role, env vars, shared files) is consulted.
func New(o config.ProviderSpec) (contracts.StorageBackend, error) {
	if o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("oss: access_key and secret_key are required")
	}
	if o.Region == "" {
		return nil, errors.New("oss: region is required")
	}
	cfg := oss.LoadDefaultConfig().
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider(o.AccessKey, o.SecretKey, o.SecurityToken)).
		WithRegion(o.Region).
		WithSignatureVersion(oss.SignatureVersionV4)
	if o.Endpoint != "" {
		cfg = cfg.WithEndpoint(o.Endpoint)
	}
	if o.Insecure {
		cfg = cfg.WithDisableSSL(true)
	}
	if o.HTTPClient != nil {
		cfg = cfg.WithHttpClient(o.HTTPClient)
	}
	return native.Adapt(&driver{client: oss.NewClient(cfg)}), nil
}

func (d *driver) Name() string { return "oss" }

func (d *driver) Capability() contracts.Capability {
	return contracts.Capability{
		CreateBucket:  true,
		DeleteBucket:  true,
		Range:         true,
		Conditional:   true,
		ListDelimiter: true,
	}
}

func (d *driver) ListBuckets(ctx context.Context) ([]contracts.Bucket, error) {
	out, err := d.client.ListBuckets(ctx, &oss.ListBucketsRequest{})
	if err != nil {
		return nil, mapErr(err, native.OpOther)
	}
	res := make([]contracts.Bucket, 0, len(out.Buckets))
	for _, b := range out.Buckets {
		res = append(res, contracts.Bucket{Name: oss.ToString(b.Name), CreationDate: oss.ToTime(b.CreationDate)})
	}
	return res, nil
}

func (d *driver) CreateBucket(ctx context.Context, bucket string) error {
	_, err := d.client.PutBucket(ctx, &oss.PutBucketRequest{Bucket: oss.Ptr(bucket)})
	return mapErr(err, native.OpCreateBucket)
}

func (d *driver) HeadBucket(ctx context.Context, bucket string) error {
	ok, err := d.client.IsBucketExist(ctx, bucket)
	if err != nil {
		return mapErr(err, native.OpBucket)
	}
	if !ok {
		return mapErr(errors.New("bucket not found"), native.OpBucket)
	}
	return nil
}

func (d *driver) DeleteBucket(ctx context.Context, bucket string) error {
	_, err := d.client.DeleteBucket(ctx, &oss.DeleteBucketRequest{Bucket: oss.Ptr(bucket)})
	return mapErr(err, native.OpDeleteBucket)
}

func (d *driver) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	in := &oss.ListObjectsV2Request{Bucket: oss.Ptr(req.Bucket), MaxKeys: clampMaxKeys(req.MaxKeys)}
	if req.Prefix != "" {
		in.Prefix = oss.Ptr(req.Prefix)
	}
	if req.Delimiter != "" {
		in.Delimiter = oss.Ptr(req.Delimiter)
	}
	if req.StartAfter != "" {
		in.StartAfter = oss.Ptr(req.StartAfter)
	}
	if req.ContinuationToken != "" {
		in.ContinuationToken = oss.Ptr(req.ContinuationToken)
	}
	if req.EncodingType != "" {
		in.EncodingType = oss.Ptr(req.EncodingType)
	}
	out, err := d.client.ListObjectsV2(ctx, in)
	if err != nil {
		return contracts.ListObjectsResult{}, mapErr(err, native.OpBucket)
	}
	res := contracts.ListObjectsResult{
		Objects:               make([]contracts.Object, 0, len(out.Contents)),
		CommonPrefixes:        make([]string, 0, len(out.CommonPrefixes)),
		IsTruncated:           out.IsTruncated,
		NextContinuationToken: oss.ToString(out.NextContinuationToken),
	}
	for _, o := range out.Contents {
		res.Objects = append(res.Objects, contracts.Object{
			Key:          oss.ToString(o.Key),
			LastModified: oss.ToTime(o.LastModified),
			ETag:         oss.ToString(o.ETag),
			Size:         o.Size,
			StorageClass: native.ValueOr(oss.ToString(o.StorageClass), "STANDARD"),
		})
	}
	for _, p := range out.CommonPrefixes {
		res.CommonPrefixes = append(res.CommonPrefixes, oss.ToString(p.Prefix))
	}
	return res, nil
}

func (d *driver) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	out, err := d.client.HeadObject(ctx, &oss.HeadObjectRequest{Bucket: oss.Ptr(bucket), Key: oss.Ptr(key)})
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return native.MakeObjectInfo(key, oss.ToString(out.ETag), oss.ToString(out.ContentType),
		oss.ToString(out.ContentMD5), out.Metadata, oss.ToString(out.StorageClass),
		out.ContentLength, oss.ToTime(out.LastModified)), nil
}

func (d *driver) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	in := &oss.GetObjectRequest{Bucket: oss.Ptr(bucket), Key: oss.Ptr(key)}
	if req.Range != nil {
		in.Range = oss.Ptr(native.FormatRange(req.Range))
	}
	if req.IfMatch != "" {
		in.IfMatch = oss.Ptr(req.IfMatch)
	}
	if req.IfNoneMatch != "" {
		in.IfNoneMatch = oss.Ptr(req.IfNoneMatch)
	}
	if req.IfModifiedSince != nil {
		in.IfModifiedSince = oss.Ptr(req.IfModifiedSince.UTC().Format(http.TimeFormat))
	}
	if req.IfUnmodifiedSince != nil {
		in.IfUnmodifiedSince = oss.Ptr(req.IfUnmodifiedSince.UTC().Format(http.TimeFormat))
	}
	out, err := d.client.GetObject(ctx, in)
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	info := native.MakeObjectInfo(key, oss.ToString(out.ETag), oss.ToString(out.ContentType),
		oss.ToString(out.ContentMD5), out.Metadata, oss.ToString(out.StorageClass),
		out.ContentLength, oss.ToTime(out.LastModified))
	return contracts.GetObjectResult{
		Info:         info,
		Body:         out.Body,
		ContentRange: oss.ToString(out.ContentRange),
	}, nil
}

func (d *driver) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	in := &oss.PutObjectRequest{Bucket: oss.Ptr(bucket), Key: oss.Ptr(key), Body: body}
	if opts.ContentType != "" {
		in.ContentType = oss.Ptr(opts.ContentType)
	}
	if opts.ContentMD5 != "" {
		in.ContentMD5 = oss.Ptr(opts.ContentMD5)
	}
	if len(opts.UserMeta) > 0 {
		in.Metadata = native.CloneMeta(opts.UserMeta)
	}
	if opts.StorageClass != "" {
		in.StorageClass = oss.StorageClassType(opts.StorageClass)
	}
	if opts.ContentLength > 0 {
		in.ContentLength = oss.Ptr(opts.ContentLength)
	}
	out, err := d.client.PutObject(ctx, in)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return native.MakeObjectInfo(key, oss.ToString(out.ETag), opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, opts.ContentLength, time.Now()), nil
}

func (d *driver) DeleteObject(ctx context.Context, bucket, key string) error {
	_, err := d.client.DeleteObject(ctx, &oss.DeleteObjectRequest{Bucket: oss.Ptr(bucket), Key: oss.Ptr(key)})
	return mapErr(err, native.OpObject)
}

func clampMaxKeys(n int) int32 {
	if n <= 0 || n > 1000 {
		return 1000
	}
	return int32(n)
}

func mapErr(err error, op native.OpKind) error {
	if err == nil {
		return nil
	}
	var se *oss.ServiceError
	if errors.As(err, &se) {
		return native.MapStatus(err, se.StatusCode, se.Code, op)
	}
	return native.MapStatus(err, 0, "", op)
}

// native.Adapt checks the private primitives contract at the call site in New.
