// Package minio implements the MinIO native object protocol driver using the
// official github.com/minio/minio-go/v7 SDK. MinIO's object-facing protocol is
// S3, so this uses MinIO's own SDK (not a generic S3-compatible preset) and
// its own SigV4 credential chain.
package minio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/backend/sigv4http"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
	sdk "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// driver maps the MinIO SDK onto the primitive operations consumed by native.Adapt.
type driver struct {
	client *sdk.Client
	// Forwarder reaches the same endpoint without the SDK so a bucket document
	// can be forwarded byte-for-byte; MinIO accepts standard SigV4. Embedding it
	// also gives the driver the bucket lifecycle methods.
	*sigv4http.Forwarder
}

// New builds a MinIO client with the backend's own static V4 credentials.
func New(o config.ProviderSpec) (contracts.StorageBackend, error) {
	if o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("minio: access_key and secret_key are required")
	}
	if o.Endpoint == "" {
		return nil, errors.New("minio: endpoint is required")
	}
	endpoint := o.Endpoint
	secure := true
	if strings.HasPrefix(endpoint, "http://") {
		secure = false
		endpoint = strings.TrimPrefix(endpoint, "http://")
	} else if strings.HasPrefix(endpoint, "https://") {
		endpoint = strings.TrimPrefix(endpoint, "https://")
	}
	endpoint = strings.TrimSuffix(endpoint, "/")
	if endpoint == "" {
		return nil, errors.New("minio: endpoint host is empty")
	}
	opts := &sdk.Options{
		Creds:        credentials.NewStaticV4(o.AccessKey, o.SecretKey, o.SecurityToken),
		Secure:       secure,
		Region:       o.Region,
		BucketLookup: sdk.BucketLookupPath,
	}
	if o.HTTPClient != nil {
		if o.HTTPClient.Transport != nil {
			opts.Transport = o.HTTPClient.Transport
		}
	}
	client, err := sdk.New(endpoint, opts)
	if err != nil {
		return nil, err
	}
	scheme := "https"
	if !secure {
		scheme = "http"
	}
	raw := &sigv4http.Forwarder{
		Endpoint:  scheme + "://" + endpoint,
		Region:    o.Region,
		AccessKey: o.AccessKey,
		SecretKey: o.SecretKey,
		HTTP:      o.HTTPClient,
	}
	return native.Adapt(&driver{client: client, Forwarder: raw}), nil
}

func (d *driver) Name() string { return "minio" }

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
	out, err := d.client.ListBuckets(ctx)
	if err != nil {
		return nil, mapErr(err, native.OpOther)
	}
	res := make([]contracts.Bucket, 0, len(out))
	for _, b := range out {
		res = append(res, contracts.Bucket{Name: b.Name, CreationDate: b.CreationDate})
	}
	return res, nil
}

func (d *driver) CreateBucket(ctx context.Context, bucket string) error {
	return mapErr(d.client.MakeBucket(ctx, bucket, sdk.MakeBucketOptions{}), native.OpCreateBucket)
}

func (d *driver) HeadBucket(ctx context.Context, bucket string) error {
	ok, err := d.client.BucketExists(ctx, bucket)
	if err != nil {
		return mapErr(err, native.OpBucket)
	}
	if !ok {
		return mapErr(errors.New("bucket not found"), native.OpBucket)
	}
	return nil
}

func (d *driver) DeleteBucket(ctx context.Context, bucket string) error {
	return mapErr(d.client.RemoveBucket(ctx, bucket), native.OpDeleteBucket)
}

func (d *driver) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	opts := sdk.ListObjectsOptions{
		Prefix:    req.Prefix,
		MaxKeys:   clampMaxKeys(req.MaxKeys),
		Recursive: req.Delimiter == "",
	}
	if req.ContinuationToken != "" {
		opts.StartAfter = req.ContinuationToken
	} else if req.StartAfter != "" {
		opts.StartAfter = req.StartAfter
	}
	res := contracts.ListObjectsResult{
		Objects:        make([]contracts.Object, 0),
		CommonPrefixes: make([]string, 0),
	}
	max := clampMaxKeys(req.MaxKeys)
	last := ""
	for info := range d.client.ListObjects(ctx, req.Bucket, opts) {
		if info.Err != nil {
			return contracts.ListObjectsResult{}, mapErr(info.Err, native.OpBucket)
		}
		if req.Delimiter != "" && strings.HasSuffix(info.Key, req.Delimiter) {
			if len(res.Objects)+len(res.CommonPrefixes) >= max {
				res.IsTruncated = true
				res.NextContinuationToken = last
				break
			}
			res.CommonPrefixes = append(res.CommonPrefixes, info.Key)
			last = info.Key
			continue
		}
		if len(res.Objects)+len(res.CommonPrefixes) >= max {
			res.IsTruncated = true
			res.NextContinuationToken = last
			break
		}
		res.Objects = append(res.Objects, contracts.Object{
			Key:          info.Key,
			LastModified: info.LastModified,
			ETag:         info.ETag,
			Size:         info.Size,
			StorageClass: native.ValueOr(info.StorageClass, "STANDARD"),
		})
		last = info.Key
	}
	return res, nil
}

func (d *driver) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	info, err := d.client.StatObject(ctx, bucket, key, sdk.StatObjectOptions{})
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return objectInfo(key, info), nil
}

func (d *driver) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	opt := sdk.GetObjectOptions{}
	contentRange := ""
	if spec := req.Range; spec != nil {
		switch {
		case spec.Suffix:
			_ = opt.SetRange(0, -spec.End)
		case spec.End < 0:
			_ = opt.SetRange(spec.Start, 0)
		default:
			_ = opt.SetRange(spec.Start, spec.End)
		}
	}
	obj, err := d.client.GetObject(ctx, bucket, key, opt)
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	info := contracts.ObjectInfo{}
	if stat, err := obj.Stat(); err == nil {
		info = objectInfo(key, stat)
	}
	if req.Range != nil {
		// obj.Stat().Size is the range length, not the full object length; a
		// separate HEAD is needed to build an accurate Content-Range.
		full, err := d.client.StatObject(ctx, bucket, key, sdk.StatObjectOptions{})
		if err == nil {
			info.Size = full.Size
			contentRange = rangeHeader(req.Range, full.Size)
		} else {
			contentRange = rangeHeader(req.Range, info.Size)
		}
	}
	return contracts.GetObjectResult{Info: info, Body: obj, ContentRange: contentRange}, nil
}

func (d *driver) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	size := opts.ContentLength
	if size <= 0 {
		size = native.ReaderSize(body)
	}
	putOpts := sdk.PutObjectOptions{
		ContentType:      opts.ContentType,
		UserMetadata:     native.CloneMeta(opts.UserMeta),
		StorageClass:     opts.StorageClass,
		DisableMultipart: size > 0,
	}
	if opts.ContentMD5 != "" {
		putOpts.SendContentMd5 = true
	}
	if size <= 0 {
		size = -1
	}
	out, err := d.client.PutObject(ctx, bucket, key, body, size, putOpts)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return native.MakeObjectInfo(key, out.ETag, opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, out.Size, time.Now()), nil
}

func (d *driver) DeleteObject(ctx context.Context, bucket, key string) error {
	return mapErr(d.client.RemoveObject(ctx, bucket, key, sdk.RemoveObjectOptions{}), native.OpObject)
}

func objectInfo(key string, info sdk.ObjectInfo) contracts.ObjectInfo {
	meta := make(map[string]string)
	for k, v := range info.UserMetadata {
		meta[k] = v
	}
	if len(meta) == 0 {
		for k, values := range info.Metadata {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "x-amz-meta-") && len(values) > 0 {
				meta[strings.TrimPrefix(lk, "x-amz-meta-")] = values[0]
			}
		}
	}
	return native.MakeObjectInfo(key, info.ETag, info.ContentType, "", meta,
		info.StorageClass, info.Size, info.LastModified)
}

func rangeHeader(spec *contracts.RangeSpec, size int64) string {
	switch {
	case spec.Suffix:
		start := size - spec.End
		if start < 0 {
			start = 0
		}
		return fmt.Sprintf("bytes %d-%d/%d", start, size-1, size)
	case spec.End < 0:
		return fmt.Sprintf("bytes %d-%d/%d", spec.Start, size-1, size)
	default:
		return fmt.Sprintf("bytes %d-%d/%d", spec.Start, spec.End, size)
	}
}

func clampMaxKeys(n int) int {
	if n <= 0 || n > 1000 {
		return 1000
	}
	return n
}

func mapErr(err error, op native.OpKind) error {
	if err == nil {
		return nil
	}
	var e *sdk.ErrorResponse
	if errors.As(err, &e) {
		return native.MapStatus(err, e.StatusCode, e.Code, op)
	}
	return native.MapStatus(err, http.StatusInternalServerError, "", op)
}

// native.Adapt checks the private primitives contract at the call site in New.
