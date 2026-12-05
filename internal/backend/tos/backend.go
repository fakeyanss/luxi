// Package tos implements the native Volcengine TOS protocol driver using the
// official github.com/volcengine/ve-tos-golang-sdk/v2 SDK. Requests use TOS
// V4 signatures and x-tos-* headers, not the S3 protocol.
package tos

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/backend/native"
	"github.com/fakeyanss/luxi/internal/config"
	"github.com/fakeyanss/luxi/internal/contracts"
	"github.com/volcengine/ve-tos-golang-sdk/v2/tos"
	"github.com/volcengine/ve-tos-golang-sdk/v2/tos/enum"
)

// driver maps the Volcengine TOS SDK onto the primitive operations consumed by native.Adapt.
type driver struct {
	client *tos.ClientV2
}

// New builds a TOS client with the backend's own static credentials. An IP
// endpoint (test or private deployment) automatically selects TOS path-style
// addressing.
func New(o config.ProviderSpec) (contracts.StorageBackend, error) {
	if o.AccessKey == "" || o.SecretKey == "" {
		return nil, errors.New("tos: access_key and secret_key are required")
	}
	if o.Endpoint == "" {
		return nil, errors.New("tos: endpoint is required")
	}
	if o.Region == "" {
		return nil, errors.New("tos: region is required")
	}
	client, err := tos.NewClientV2(o.Endpoint,
		tos.WithRegion(o.Region),
		tos.WithCredentialsProvider(tos.NewStaticCredentialsProvider(o.AccessKey, o.SecretKey, o.SecurityToken)),
	)
	if err != nil {
		return nil, err
	}
	return native.Adapt(&driver{client: client}), nil
}

func (d *driver) Name() string { return "tos" }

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
	out, err := d.client.ListBuckets(ctx, &tos.ListBucketsInput{})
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
	_, err := d.client.CreateBucketV2(ctx, &tos.CreateBucketV2Input{Bucket: bucket})
	return mapErr(err, native.OpCreateBucket)
}

func (d *driver) HeadBucket(ctx context.Context, bucket string) error {
	_, err := d.client.HeadBucket(ctx, &tos.HeadBucketInput{Bucket: bucket})
	return mapErr(err, native.OpBucket)
}

func (d *driver) DeleteBucket(ctx context.Context, bucket string) error {
	_, err := d.client.DeleteBucket(ctx, &tos.DeleteBucketInput{Bucket: bucket})
	return mapErr(err, native.OpDeleteBucket)
}

func (d *driver) ListObjects(ctx context.Context, req contracts.ListObjectsRequest) (contracts.ListObjectsResult, error) {
	in := &tos.ListObjectsV2Input{Bucket: req.Bucket}
	in.Prefix = req.Prefix
	in.Delimiter = req.Delimiter
	in.EncodingType = req.EncodingType
	in.MaxKeys = clampMaxKeys(req.MaxKeys)
	// TOS V2 listing is marker based; luxi's continuation token is the marker.
	if req.ContinuationToken != "" {
		in.Marker = req.ContinuationToken
	} else if req.StartAfter != "" {
		in.Marker = req.StartAfter
	}
	out, err := d.client.ListObjectsV2(ctx, in)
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
		res.Objects = append(res.Objects, contracts.Object{
			Key:          o.Key,
			LastModified: o.LastModified,
			ETag:         o.ETag,
			Size:         o.Size,
			StorageClass: native.ValueOr(string(o.StorageClass), "STANDARD"),
		})
	}
	for _, p := range out.CommonPrefixes {
		res.CommonPrefixes = append(res.CommonPrefixes, p.Prefix)
	}
	return res, nil
}

func (d *driver) HeadObject(ctx context.Context, bucket, key string) (contracts.ObjectInfo, error) {
	out, err := d.client.HeadObjectV2(ctx, &tos.HeadObjectV2Input{Bucket: bucket, Key: key})
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return objectInfo(key, out.ObjectMetaV2), nil
}

func (d *driver) GetObject(ctx context.Context, bucket, key string, req contracts.GetObjectRequest) (contracts.GetObjectResult, error) {
	in := &tos.GetObjectV2Input{Bucket: bucket, Key: key}
	if req.Range != nil {
		in.Range = native.FormatRange(req.Range)
	}
	out, err := d.client.GetObjectV2(ctx, in)
	if err != nil {
		return contracts.GetObjectResult{}, mapErr(err, native.OpObject)
	}
	return contracts.GetObjectResult{
		Info:         objectInfo(key, out.ObjectMetaV2),
		Body:         out.Content,
		ContentRange: out.ContentRange,
	}, nil
}

func (d *driver) PutObject(ctx context.Context, bucket, key string, body io.Reader, opts contracts.PutObjectOptions) (contracts.ObjectInfo, error) {
	in := &tos.PutObjectV2Input{
		PutObjectBasicInput: tos.PutObjectBasicInput{
			Bucket:        bucket,
			Key:           key,
			ContentLength: opts.ContentLength,
			ContentMD5:    opts.ContentMD5,
			ContentType:   opts.ContentType,
			Meta:          native.CloneMeta(opts.UserMeta),
		},
		Content: body,
	}
	if opts.StorageClass != "" {
		in.StorageClass = enum.StorageClassType(opts.StorageClass)
	}
	out, err := d.client.PutObjectV2(ctx, in)
	if err != nil {
		return contracts.ObjectInfo{}, mapErr(err, native.OpObject)
	}
	return native.MakeObjectInfo(key, out.ETag, opts.ContentType, opts.ContentMD5,
		opts.UserMeta, opts.StorageClass, opts.ContentLength, time.Now()), nil
}

func (d *driver) DeleteObject(ctx context.Context, bucket, key string) error {
	_, err := d.client.DeleteObjectV2(ctx, &tos.DeleteObjectV2Input{Bucket: bucket, Key: key})
	return mapErr(err, native.OpObject)
}

func objectInfo(key string, m tos.ObjectMetaV2) contracts.ObjectInfo {
	meta := make(map[string]string)
	if m.Meta != nil {
		m.Meta.Range(func(k, v string) bool {
			meta[strings.TrimPrefix(strings.ToLower(k), "x-tos-meta-")] = v
			return true
		})
	}
	return native.MakeObjectInfo(key, m.ETag, m.ContentType, "", meta,
		string(m.StorageClass), m.ContentLength, m.LastModified)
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
	var se *tos.TosServerError
	if errors.As(err, &se) {
		return native.MapStatus(err, se.StatusCode, se.Code, op)
	}
	return native.MapStatus(err, 0, "", op)
}

// native.Adapt checks the private primitives contract at the call site in New.
