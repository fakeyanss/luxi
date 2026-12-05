// Package bos implements the native Baidu Cloud BOS protocol driver using the
// official github.com/baidubce/bce-sdk-go SDK. Requests use BCE signatures and
// x-bce-* headers, not the S3 protocol.
package bos

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/baidubce/bce-sdk-go/bce"
	"github.com/baidubce/bce-sdk-go/services/bos"
	"github.com/baidubce/bce-sdk-go/services/bos/api"
	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
)

// driver maps the Baidu BOS SDK onto the primitive operations consumed by native.Adapt.
type driver struct {
	client *bos.Client
}

// New builds a BOS client with the backend's own static credentials and
// path-style addressing (which also works with IP-based private endpoints).
func New(o config.ProviderSpec) (contracts.StorageBackend, error) {
	if o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("bos: access_key and secret_key are required")
	}
	if o.Endpoint == "" {
		return nil, errors.New("bos: endpoint is required")
	}
	cfg := bos.NewBosClientConfig(o.AccessKey, o.SecretKey, o.Endpoint)
	cfg.PathStyleEnable = true
	if o.HTTPClient != nil {
		cfg.HTTPClient = o.HTTPClient
		cfg.ExclusiveHTTPClient = true
	}
	client, err := bos.NewClientWithConfig(cfg)
	if err != nil {
		return nil, err
	}
	return native.Adapt(&driver{client: client}), nil
}

func (d *driver) Name() string { return "bos" }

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
	out, err := d.client.ListBuckets()
	if err != nil {
		return nil, mapErr(err, native.OpOther)
	}
	res := make([]contracts.Bucket, 0, len(out.Buckets))
	for _, b := range out.Buckets {
		t, _ := time.Parse(time.RFC3339, b.CreationDate)
		res = append(res, contracts.Bucket{Name: b.Name, CreationDate: t})
	}
	return res, nil
}

func (d *driver) CreateBucket(ctx context.Context, bucket string) error {
	_, err := d.client.PutBucket(bucket)
	return mapErr(err, native.OpCreateBucket)
}

func (d *driver) HeadBucket(ctx context.Context, bucket string) error {
	return mapErr(d.client.HeadBucket(bucket), native.OpBucket)
}

func (d *driver) DeleteBucket(ctx context.Context, bucket string) error {
	return mapErr(d.client.DeleteBucket(bucket), native.OpDeleteBucket)
}

func (d *driver) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	args := &api.ListObjectsArgs{
		Prefix:    req.Prefix,
		Delimiter: req.Delimiter,
		MaxKeys:   clampMaxKeys(req.MaxKeys),
	}
	if req.ContinuationToken != "" {
		args.Marker = req.ContinuationToken
	} else if req.StartAfter != "" {
		args.Marker = req.StartAfter
	}
	out, err := d.client.ListObjects(req.Bucket, args)
	if err != nil {
		return contracts.ListObjectsResult{}, mapErr(err, native.OpBucket)
	}
	res := contracts.ListObjectsResult{
		Objects:               make([]contracts.Object, 0, len(out.Contents)),
		CommonPrefixes:        make([]string, 0, len(out.CommonPrefixes)),
		IsTruncated:           out.IsTruncated,
		NextContinuationToken: out.NextMarker,
	}
	for _, o := range out.Contents {
		t, _ := time.Parse(time.RFC3339, o.LastModified)
		res.Objects = append(res.Objects, contracts.Object{
			Key:          o.Key,
			LastModified: t,
			ETag:         o.ETag,
			Size:         int64(o.Size),
			StorageClass: native.ValueOr(o.StorageClass, "STANDARD"),
		})
	}
	for _, p := range out.CommonPrefixes {
		res.CommonPrefixes = append(res.CommonPrefixes, p.Prefix)
	}
	return res, nil
}

func (d *driver) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	out, err := d.client.GetObjectMeta(bucket, key)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return objectInfo(key, out.ObjectMeta), nil
}

func (d *driver) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	ranges, err := d.rangesFor(bucket, key, req.Range)
	if err != nil {
		return contracts.GetObjectResult{}, err
	}
	out, err := d.client.GetObject(bucket, key, nil, ranges...)
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	return contracts.GetObjectResult{
		Info:         objectInfo(key, out.ObjectMeta),
		Body:         out.Body,
		ContentRange: out.ContentRange,
	}, nil
}

// rangesFor converts the normalized S3 range into BOS's int64 variadic form.
// A suffix range needs the object size, so it is resolved with a HEAD first.
func (d *driver) rangesFor(bucket, key string, spec *contracts.RangeSpec) ([]int64, error) {
	if spec == nil {
		return nil, nil
	}
	if spec.Suffix {
		meta, err := d.client.GetObjectMeta(bucket, key)
		if err != nil {
			return nil, mapErr(err, native.OpObject)
		}
		start := meta.ContentLength - spec.End
		if start < 0 {
			start = 0
		}
		return []int64{start, meta.ContentLength - 1}, nil
	}
	if spec.End < 0 {
		return []int64{spec.Start}, nil
	}
	return []int64{spec.Start, spec.End}, nil
}

func (d *driver) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	size := opts.ContentLength
	if size <= 0 {
		size = native.ReaderSize(body)
	}
	bosBody, err := bce.NewBodyFromReaderV2(body, size)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	args := &api.PutObjectArgs{
		ContentType:   opts.ContentType,
		ContentMD5:    opts.ContentMD5,
		ContentLength: size,
		UserMeta:      native.CloneMeta(opts.UserMeta),
		StorageClass:  opts.StorageClass,
	}
	etag, err := d.client.PutObjectWithContext(ctx, bucket, key, bosBody, args)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return native.MakeObjectInfo(key, etag, opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, size, time.Now()), nil
}

func (d *driver) DeleteObject(ctx context.Context, bucket, key string) error {
	return mapErr(d.client.DeleteObject(bucket, key), native.OpObject)
}

func objectInfo(key string, m api.ObjectMeta) contracts.ObjectInfo {
	t, _ := http.ParseTime(m.LastModified)
	meta := make(map[string]string)
	for k, v := range m.UserMeta {
		meta[strings.TrimPrefix(strings.ToLower(k), "x-bce-meta-")] = v
	}
	return native.MakeObjectInfo(key, m.ETag, m.ContentType, m.ContentMD5, meta,
		m.StorageClass, m.ContentLength, t)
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
	var se *bce.BceServiceError
	if errors.As(err, &se) {
		return native.MapStatus(err, se.StatusCode, se.Code, op)
	}
	return native.MapStatus(err, 0, "", op)
}

// native.Adapt checks the private primitives contract at the call site in New.
